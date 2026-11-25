package acp

import (
	"strings"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// The session's model picker as ACP config options. The engine's catalog
// picker (scope topic) is the source: the models and modes the thread's
// root allows, and the thread's current selection. A pick is stored on the
// thread with update_thread, as the chat TUI does, and applies from the
// next turn on; the global default never changes.

// Config option ids.
const (
	optionModel    = "model"
	optionThinking = "thinking"
)

const (
	groupModes   = "modes"
	groupCurrent = "current"
)

// selection is what the options show as chosen: a mode reference, or a
// model spec, and the matching picker model when there is one.
type selection struct {
	mode  string
	spec  string
	model *chat.PickerModel
}

// selected is the picker's current selection, or pending when a pick waits
// for the thread's first message.
func selected(pk chat.Picker, pending string) selection {
	sel := pk.Override
	if pending != "" {
		sel = pending
	}
	if strings.HasPrefix(sel, "mode:") {
		return selection{mode: sel}
	}
	spec := pk.Model
	if pending != "" {
		spec = pending
	}
	for i := range pk.Models {
		if pk.Models[i].Matches(spec) {
			return selection{spec: spec, model: &pk.Models[i]}
		}
	}
	return selection{spec: spec}
}

// providerKey is the part of a model id before its first `:`.
func providerKey(id string) string {
	key, _, _ := strings.Cut(id, ":")
	return key
}

func modelName(md chat.PickerModel) string {
	if _, rest, ok := strings.Cut(md.Name, ":"); ok && rest != "" {
		return rest
	}
	return md.Name
}

// configOptions are the model option and, for a model with thinking
// levels, the thinking option.
func configOptions(pk chat.Picker, pending string) []configOption {
	sel := selected(pk, pending)
	model := configOption{ID: optionModel, Name: "Model", Category: "model", Type: "select"}
	if len(pk.Modes) > 0 {
		g := configGroup{Group: groupModes, Name: "Modes"}
		for _, m := range pk.Modes {
			g.Options = append(g.Options, configValue{Value: m.Ref, Name: m.Name, Description: m.Ref})
		}
		model.Options = append(model.Options, g)
	}
	switch {
	case sel.mode != "":
		model.CurrentValue = sel.mode
	case sel.model != nil:
		model.CurrentValue = sel.model.ID
	default:
		// The current model is not one the picker lists (a configured
		// default outside the registry): it is still the value in use.
		label := pk.Label
		if label == "" {
			label = sel.spec
		}
		model.CurrentValue = sel.spec
		model.Options = append(model.Options, configGroup{Group: groupCurrent, Name: "Current", Options: []configValue{{Value: sel.spec, Name: label}}})
	}
	if sel.mode != "" && !hasValue(model.Options, sel.mode) {
		model.Options = append([]configGroup{{Group: groupCurrent, Name: "Current", Options: []configValue{{Value: sel.mode, Name: strings.TrimPrefix(sel.mode, "mode:")}}}}, model.Options...)
	}
	byProvider := map[string]int{}
	for _, md := range pk.Models {
		key := providerKey(md.ID)
		i, ok := byProvider[key]
		if !ok {
			name := pk.ProviderLabels[key]
			if name == "" {
				name = key
			}
			model.Options = append(model.Options, configGroup{Group: "provider:" + key, Name: name})
			i = len(model.Options) - 1
			byProvider[key] = i
		}
		model.Options[i].Options = append(model.Options[i].Options, configValue{Value: md.ID, Name: modelName(md), Description: md.Name})
	}
	options := []configOption{model}
	if sel.model == nil || len(sel.model.Specs) <= 1 {
		return options
	}
	thinking := configOption{ID: optionThinking, Name: "Thinking", Category: "thought_level", Type: "select"}
	levels := sel.model.Levels()
	g := configGroup{Group: "levels", Name: "Thinking level"}
	for _, level := range levels {
		g.Options = append(g.Options, configValue{Value: level, Name: level})
		if sel.model.Specs[level] == sel.spec {
			thinking.CurrentValue = level
		}
	}
	if thinking.CurrentValue == "" {
		for _, level := range levels {
			if strings.EqualFold(level, pk.Thinking) {
				thinking.CurrentValue = level
			}
		}
	}
	if thinking.CurrentValue == "" {
		thinking.CurrentValue = levels[0]
	}
	thinking.Options = []configGroup{g}
	return append(options, thinking)
}

func hasValue(groups []configGroup, value string) bool {
	for _, g := range groups {
		for _, v := range g.Options {
			if v.Value == value {
				return true
			}
		}
	}
	return false
}

// pickSpec is the selection a set_config_option stores, or "" when the
// value is not one of the option's values.
func pickSpec(pk chat.Picker, pending, configID, value string) string {
	switch configID {
	case optionModel:
		options := configOptions(pk, pending)
		if !hasValue(options[0].Options, value) {
			return ""
		}
		// A model keeps the thinking level shown now when it has it.
		if len(options) > 1 {
			for _, md := range pk.Models {
				if md.ID == value {
					if spec := md.Specs[options[1].CurrentValue]; spec != "" {
						return spec
					}
				}
			}
		}
		return value
	case optionThinking:
		sel := selected(pk, pending)
		if sel.model == nil {
			return ""
		}
		return sel.model.Specs[value]
	}
	return ""
}
