package store

import (
	"context"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	storepb "github.com/usememos/memos/proto/gen/store"
)

// ErrInvalidFieldMask marks an update mask whose paths do not name fields of
// the setting they update. The API maps it to InvalidArgument.
var ErrInvalidFieldMask = errors.New("invalid update mask")

type maskStepKind uint8

const (
	maskFieldStep maskStepKind = iota
	maskListStep
	maskMapStep
)

// maskStep is one resolved field access inside a mask path.
type maskStep struct {
	field protoreflect.FieldDescriptor
	kind  maskStepKind
	key   string
	index int
}

// fieldByName finds a field by its proto name or JSON name. API field masks use
// snake_case, while canonical FieldMask JSON uses camelCase; accepting both
// keeps the lookup tolerant of either spelling.
func fieldByName(descriptor protoreflect.MessageDescriptor, name string) protoreflect.FieldDescriptor {
	fields := descriptor.Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		if field.Name() == protoreflect.Name(name) || field.JSONName() == name {
			return field
		}
	}
	return nil
}

// splitMaskSegment splits "storages[0]" or `tags["bug"]` into its field name
// and key. A segment without brackets returns itself as the field name.
func splitMaskSegment(segment string) (name, key string, indexed, bracketed bool) {
	bracket := strings.IndexByte(segment, '[')
	if bracket < 0 || !strings.HasSuffix(segment, "]") {
		return segment, "", false, false
	}
	name = segment[:bracket]
	key = strings.Trim(segment[bracket+1:len(segment)-1], `"'`)
	_, err := strconv.Atoi(key)
	return name, key, err == nil, true
}

// resolveMaskPath parses one dotted mask path into field steps, validating
// every step against the message descriptor. Map entries accept both
// `tags["bug"]` and a dotted key such as "tags.bug"; list entries use
// "storages[0]".
func resolveMaskPath(descriptor protoreflect.MessageDescriptor, path string) ([]maskStep, error) {
	segments := strings.Split(path, ".")
	steps := make([]maskStep, 0, len(segments))
	current := descriptor
	for position := 0; position < len(segments); position++ {
		segment := segments[position]
		name, key, indexed, bracketed := splitMaskSegment(segment)
		field := fieldByName(current, name)
		if field == nil {
			return nil, errors.Wrapf(ErrInvalidFieldMask, "unknown field %q in path %q", segment, path)
		}
		terminal := position == len(segments)-1

		switch {
		case indexed:
			if !field.IsList() || field.Kind() != protoreflect.MessageKind {
				return nil, errors.Wrapf(ErrInvalidFieldMask, "field %q is not a list of messages", name)
			}
			index, _ := strconv.Atoi(key)
			steps = append(steps, maskStep{field: field, kind: maskListStep, index: index})
			if !terminal {
				current = field.Message()
			}
		case bracketed:
			if !field.IsMap() || field.MapValue().Kind() != protoreflect.MessageKind {
				return nil, errors.Wrapf(ErrInvalidFieldMask, "field %q is not a message map", name)
			}
			steps = append(steps, maskStep{field: field, kind: maskMapStep, key: key})
			if !terminal {
				current = field.MapValue().Message()
			}
		case field.IsMap():
			if terminal {
				steps = append(steps, maskStep{field: field, kind: maskFieldStep})
				continue
			}
			if field.MapValue().Kind() != protoreflect.MessageKind && position+2 < len(segments) {
				return nil, errors.Wrapf(ErrInvalidFieldMask, "map %q does not hold messages", name)
			}
			// A dotted map key is the next segment: "tags.bug" or
			// "tags.bug.blur_content".
			position++
			steps = append(steps, maskStep{field: field, kind: maskMapStep, key: segments[position]})
			if position < len(segments)-1 {
				current = field.MapValue().Message()
			}
		case field.IsList():
			if !terminal {
				return nil, errors.Wrapf(ErrInvalidFieldMask, "list %q needs an index", name)
			}
			steps = append(steps, maskStep{field: field, kind: maskFieldStep})
		case field.Kind() == protoreflect.MessageKind || field.Kind() == protoreflect.GroupKind:
			steps = append(steps, maskStep{field: field, kind: maskFieldStep})
			if !terminal {
				current = field.Message()
			}
		default:
			if !terminal {
				return nil, errors.Wrapf(ErrInvalidFieldMask, "field %q is not a message", name)
			}
			steps = append(steps, maskStep{field: field, kind: maskFieldStep})
		}
	}
	return steps, nil
}

// mergeFieldMask merges the masked fields of source into target, keeping
// every field the mask does not name at its stored value. The caller is
// responsible for seeding target with the stored value.
func mergeFieldMask(target, source protoreflect.Message, paths []string) error {
	for _, path := range paths {
		steps, err := resolveMaskPath(target.Descriptor(), path)
		if err != nil {
			return err
		}
		if err := mergeMaskSteps(target, source, steps); err != nil {
			return err
		}
	}
	return nil
}

// mergeMaskSteps applies one resolved mask path from source into target.
func mergeMaskSteps(target, source protoreflect.Message, steps []maskStep) error {
	currentTarget := target
	currentSource := source
	for position, step := range steps {
		terminal := position == len(steps)-1
		field := step.field
		switch step.kind {
		case maskListStep:
			sourceList := currentSource.Get(field).List()
			if step.index < 0 || step.index >= sourceList.Len() {
				return errors.Wrapf(ErrInvalidFieldMask, "list index %d is out of range", step.index)
			}
			targetList := currentTarget.Mutable(field).List()
			for targetList.Len() <= step.index {
				targetList.Append(targetList.NewElement())
			}
			if terminal {
				targetList.Set(step.index, cloneMaskValue(sourceList.Get(step.index)))
				return nil
			}
			currentTarget = targetList.Get(step.index).Message()
			currentSource = sourceList.Get(step.index).Message()
		case maskMapStep:
			key := protoreflect.ValueOfString(step.key).MapKey()
			sourceValue := currentSource.Get(field).Map().Get(key)
			if !sourceValue.IsValid() {
				return nil
			}
			targetMap := currentTarget.Mutable(field).Map()
			if terminal {
				if field.MapValue().Kind() == protoreflect.MessageKind || field.MapValue().Kind() == protoreflect.GroupKind {
					targetMap.Set(key, cloneMaskValue(sourceValue))
				} else {
					targetMap.Set(key, sourceValue)
				}
				return nil
			}
			currentTarget = targetMap.Mutable(key).Message()
			currentSource = sourceValue.Message()
		case maskFieldStep:
			if terminal {
				applyMaskedField(currentTarget, currentSource, field)
				return nil
			}
			if !currentTarget.Has(field) {
				currentTarget.Set(field, currentTarget.NewField(field))
			}
			currentTarget = currentTarget.Get(field).Message()
			if currentSource.Has(field) {
				currentSource = currentSource.Get(field).Message()
			} else {
				currentSource = currentSource.NewField(field).Message()
			}
		}
	}
	return nil
}

// applyMaskedField writes the terminal field of one path from source into
// target. A message, map or list is replaced whole; a scalar is set even when
// it carries its zero value, so naming a field can clear it.
func applyMaskedField(target, source protoreflect.Message, field protoreflect.FieldDescriptor) {
	if field.IsMap() || field.IsList() {
		if source.Has(field) {
			target.Set(field, source.Get(field))
		} else {
			target.Clear(field)
		}
		return
	}
	if field.Kind() == protoreflect.MessageKind || field.Kind() == protoreflect.GroupKind {
		if source.Has(field) {
			target.Set(field, cloneMaskValue(source.Get(field)))
		} else {
			target.Clear(field)
		}
		return
	}
	if field.HasPresence() && !source.Has(field) {
		target.Clear(field)
		return
	}
	target.Set(field, source.Get(field))
}

func cloneMaskValue(value protoreflect.Value) protoreflect.Value {
	return protoreflect.ValueOfMessage(proto.Clone(value.Message().Interface()).ProtoReflect())
}

// MergeInstanceSetting applies relative mask paths to the stored value of the
// same key and returns the complete setting ready to write. Every other field
// keeps its stored value. Unknown paths fail with ErrInvalidFieldMask before
// anything is written.
func (s *Store) MergeInstanceSetting(ctx context.Context, update *storepb.InstanceSetting, paths []string) (*storepb.InstanceSetting, error) {
	if update == nil {
		return nil, errors.New("instance setting is required")
	}
	if len(paths) == 0 {
		return nil, errors.Wrap(ErrInvalidFieldMask, "update mask has no paths")
	}
	source, err := instanceSettingWrapper(update)
	if err != nil {
		return nil, err
	}

	existingSetting, err := s.GetUncachedInstanceSetting(ctx, &FindInstanceSetting{Name: update.Key.String()})
	if err != nil {
		return nil, errors.Wrap(err, "failed to read existing instance setting")
	}

	merged := proto.CloneOf(update)
	target, err := instanceSettingWrapper(merged)
	if err != nil {
		return nil, err
	}
	proto.Reset(target)
	if existingSetting != nil && existingSetting.Key == update.Key {
		existingWrapper, err := instanceSettingWrapper(existingSetting)
		if err != nil {
			return nil, err
		}
		proto.Merge(target, proto.CloneOf(existingWrapper))
	}
	if err := mergeFieldMask(target.ProtoReflect(), source.ProtoReflect(), paths); err != nil {
		return nil, err
	}
	return merged, nil
}

// MaskedUpsertInstanceSetting merges update with the stored value according to
// relative paths, then writes the result through the normal upsert path so the
// instance setting cache and the storage driver cache are invalidated. An empty
// mask keeps the legacy whole-setting replacement behavior.
func (s *Store) MaskedUpsertInstanceSetting(ctx context.Context, update *storepb.InstanceSetting, paths []string) (*storepb.InstanceSetting, error) {
	if update == nil {
		return nil, errors.New("instance setting is required")
	}
	if len(paths) == 0 {
		return s.UpsertInstanceSetting(ctx, update)
	}
	merged, err := s.MergeInstanceSetting(ctx, update, paths)
	if err != nil {
		return nil, err
	}
	return s.UpsertInstanceSetting(ctx, merged)
}

// instanceSettingWrapper returns the inner setting message an InstanceSetting
// carries, such as InstanceNotificationSetting.
func instanceSettingWrapper(setting *storepb.InstanceSetting) (proto.Message, error) {
	switch value := setting.Value.(type) {
	case *storepb.InstanceSetting_GeneralSetting:
		return value.GeneralSetting, nil
	case *storepb.InstanceSetting_StorageSetting:
		return value.StorageSetting, nil
	case *storepb.InstanceSetting_TagsSetting:
		return value.TagsSetting, nil
	case *storepb.InstanceSetting_NotificationSetting:
		return value.NotificationSetting, nil
	case *storepb.InstanceSetting_AiSetting:
		return value.AiSetting, nil
	case *storepb.InstanceSetting_AccessSetting:
		return value.AccessSetting, nil
	case *storepb.InstanceSetting_UsageLimitsSetting:
		return value.UsageLimitsSetting, nil
	case *storepb.InstanceSetting_BasicSetting:
		return value.BasicSetting, nil
	default:
		return nil, errors.Wrapf(ErrInvalidFieldMask, "setting %s carries no value", setting.Key)
	}
}
