package acpx

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	acp "github.com/coder/acp-go-sdk"
)

// Categories of the options agents have in common.
const (
	CategoryMode         = "mode"
	CategoryModel        = "model"
	CategoryThoughtLevel = "thought_level"
	CategorySpeed        = "speed"
)

// ConfigOption is one of a session's options, in either protocol version: a choice among Values, or a
// switch (Boolean), whose Current is "true" or "false".
type ConfigOption struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Category string        `json:"category,omitempty"`
	Boolean  bool          `json:"boolean,omitempty"`
	Current  string        `json:"current"`
	Values   []ConfigValue `json:"values,omitempty"`
}

// ConfigValue is one choice of an option.
type ConfigValue struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ParseOptions reads a session's options (an SDK []SessionConfigOption of either version, or its
// JSON). An option of a type neither version defines is left out.
func ParseOptions(v any) ([]ConfigOption, error) {
	b, err := wireJSON(v)
	if err != nil {
		return nil, err
	}
	type value struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	}
	var wire []struct {
		ID       string          `json:"id"`       // v1
		ConfigID string          `json:"configId"` // v2
		Name     string          `json:"name"`
		Category string          `json:"category"`
		Type     string          `json:"type"`
		Current  json.RawMessage `json:"currentValue"`
		Options  []struct {
			value
			Options []value `json:"options"` // a group
		} `json:"options"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		return nil, fmt.Errorf("acpx: options: %w", err)
	}
	var out []ConfigOption
	for _, w := range wire {
		o := ConfigOption{ID: w.ID + w.ConfigID, Name: w.Name, Category: w.Category}
		switch w.Type {
		case "boolean":
			o.Boolean, o.Current = true, string(w.Current)
		case "select":
			_ = json.Unmarshal(w.Current, &o.Current)
			for _, c := range w.Options {
				if c.Options == nil {
					o.Values = append(o.Values, ConfigValue{ID: c.Value, Name: c.Name})
				}
				for _, g := range c.Options {
					o.Values = append(o.Values, ConfigValue{ID: g.Value, Name: g.Name})
				}
			}
		default:
			continue
		}
		out = append(out, o)
	}
	return out, nil
}

// Setting names what to select and how a wanted value matches the agent's own.
type Setting struct {
	Name     string // for messages: "mode", "model"… (a caller may name its own setting)
	Category string // of the option; or
	ID       string // the option's own id, for one with no category
	// Modes: fall back to the session's modes (session/set_mode, ACP v1) when the agent has no
	// option of the category. Only for the mode.
	Modes bool
	// Match picks the agent's value for want among its choices ("": none); nil: the value itself.
	Match func(values []ConfigValue, want string) string
}

// The settings a client can make; copy one and change Name to report it under the client's own name.
var (
	ModeSetting = Setting{Name: "mode", Category: CategoryMode, Modes: true}
	// ModelSetting matches the model's name, a provider-qualified value (OpenCode's
	// anthropic/claude-…) or an option of that display name.
	ModelSetting = Setting{Name: "model", Category: CategoryModel, Match: MatchModel}
	// ThoughtLevelSetting is the reasoning level (codex-acp reasoning_effort, OpenCode effort,
	// Hermes reasoning_effort): its value or display name.
	ThoughtLevelSetting = Setting{Name: "thought_level", Category: CategoryThoughtLevel, Match: MatchValueOrName}
	// SpeedSetting is how fast the model answers: its value or display name.
	SpeedSetting = Setting{Name: "speed", Category: CategorySpeed, Match: MatchValueOrName}
)

// Find is the option the setting is about, nil when there is none.
func (s Setting) Find(options []ConfigOption) *ConfigOption {
	for i, o := range options {
		if (s.ID != "" && o.ID == s.ID) || (s.ID == "" && s.Category != "" && o.Category == s.Category) {
			return &options[i]
		}
	}
	return nil
}

// Choose is the value to send for want: change is false when the option has it already. A value
// the agent does not offer is an error.
func (s Setting) Choose(o *ConfigOption, want string) (value string, change bool, err error) {
	switch {
	case o.Boolean:
		b, err := strconv.ParseBool(want)
		if err != nil {
			return "", false, fmt.Errorf("%s is a switch: %q is neither true nor false", s.Name, want)
		}
		value = strconv.FormatBool(b)
	case s.Match != nil:
		value = s.Match(o.Values, want)
	case slices.ContainsFunc(o.Values, func(v ConfigValue) bool { return v.ID == want }):
		value = want
	}
	if value == "" {
		return "", false, fmt.Errorf("%s %q is not one the agent offers %v: it stays %q", s.Name, want, valueIDs(o.Values), o.Current)
	}
	return value, value != o.Current, nil
}

// SessionState is what the agent said about a session when it opened (new, load, resume): its
// modes and its configuration options. Either may be absent.
type SessionState struct {
	Modes   *acp.SessionModeState
	Options []acp.SessionConfigOption
}

// Configurer is what changing a session's configuration needs of a connection.
type Configurer interface {
	SetSessionMode(ctx context.Context, params acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error)
	SetSessionConfigOption(ctx context.Context, params acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error)
}

// Configure selects want for the setting in a session and returns the session's state after it:
// selecting one option may change the others (codex-acp offers other reasoning levels for another
// model), so the next Configure is to be given that state. It changes nothing when the session
// already has the value; what cannot be applied (no such option, a value the agent does not
// offer, a refusal) is returned as an error to report, with the state unchanged, and the session
// keeps the agent's own value. A switch takes "true" and "false".
func Configure(ctx context.Context, cf Configurer, sid acp.SessionId, st SessionState, s Setting, want string) (SessionState, error) {
	if want == "" {
		return st, nil
	}
	options, err := ParseOptions(st.Options)
	if err != nil {
		return st, err
	}
	opt := s.Find(options)
	if opt == nil {
		return configureMode(ctx, cf, sid, st, s, want)
	}
	value, change, err := s.Choose(opt, want)
	if err != nil || !change {
		return st, err
	}
	req := acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
		SessionId: sid, ConfigId: acp.SessionConfigId(opt.ID), Value: acp.SessionConfigValueId(value)}}
	if opt.Boolean {
		req = acp.SetSessionConfigOptionRequest{Boolean: &acp.SetSessionConfigOptionBoolean{
			SessionId: sid, ConfigId: acp.SessionConfigId(opt.ID), Type: "boolean", Value: value == "true"}}
	}
	resp, err := cf.SetSessionConfigOption(ctx, req)
	if err != nil {
		return st, fmt.Errorf("acp session/set_config_option %s=%s: %w", opt.ID, value, err)
	}
	next := st
	if len(resp.ConfigOptions) > 0 {
		next.Options = resp.ConfigOptions // the agent's options as they are now
	} else {
		next.Options = withCurrent(st.Options, opt.ID, value)
	}
	return next, nil
}

func configureMode(ctx context.Context, cf Configurer, sid acp.SessionId, st SessionState, s Setting, want string) (SessionState, error) {
	if !s.Modes {
		return st, fmt.Errorf("the agent offers no %s option: %s %q is left to its configuration", s.Category+s.ID, s.Name, want)
	}
	if st.Modes == nil || len(st.Modes.AvailableModes) == 0 {
		return st, fmt.Errorf("the agent declares no session modes: %s %q is not applied", s.Name, want)
	}
	var ids []string
	for _, m := range st.Modes.AvailableModes {
		ids = append(ids, string(m.Id))
	}
	if !slices.Contains(ids, want) {
		return st, fmt.Errorf("%s %q is not a mode the agent offers %v: the agent stays in %q", s.Name, want, ids, st.Modes.CurrentModeId)
	}
	if string(st.Modes.CurrentModeId) == want {
		return st, nil
	}
	if _, err := cf.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: sid, ModeId: acp.SessionModeId(want)}); err != nil {
		return st, fmt.Errorf("acp session/set_mode %s: %w", want, err)
	}
	next := st
	modes := *st.Modes
	modes.CurrentModeId = acp.SessionModeId(want)
	next.Modes = &modes
	return next, nil
}

// withCurrent is options with the option id set to value (an agent that answered a change
// without its options).
func withCurrent(options []acp.SessionConfigOption, id, value string) []acp.SessionConfigOption {
	out := slices.Clone(options)
	for i, o := range out {
		switch {
		case o.Select != nil && string(o.Select.Id) == id:
			sel := *o.Select
			sel.CurrentValue = acp.SessionConfigValueId(value)
			out[i].Select = &sel
		case o.Boolean != nil && string(o.Boolean.Id) == id:
			b := *o.Boolean
			b.CurrentValue = value == "true"
			out[i].Boolean = &b
		}
	}
	return out
}

// MatchModel picks the value that is the model's name, else one that ends in /<name>, else one
// whose display name is it.
func MatchModel(values []ConfigValue, model string) string {
	return firstMatch(values,
		func(v ConfigValue) bool { return v.ID == model },
		func(v ConfigValue) bool { return strings.HasSuffix(v.ID, "/"+model) },
		func(v ConfigValue) bool { return strings.EqualFold(v.Name, model) })
}

// MatchValueOrName picks the value that is want, else one whose display name is it.
func MatchValueOrName(values []ConfigValue, want string) string {
	return firstMatch(values,
		func(v ConfigValue) bool { return v.ID == want },
		func(v ConfigValue) bool { return strings.EqualFold(v.Name, want) })
}

func firstMatch(values []ConfigValue, tests ...func(ConfigValue) bool) string {
	for _, test := range tests {
		if i := slices.IndexFunc(values, test); i >= 0 {
			return values[i].ID
		}
	}
	return ""
}

func valueIDs(values []ConfigValue) []string {
	var ids []string
	for _, v := range values {
		if len(ids) == 12 {
			return append(ids, "…")
		}
		ids = append(ids, v.ID)
	}
	return ids
}
