package acpx

import (
	"context"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

type recordingConfigurer struct{ calls []string }

func (r *recordingConfigurer) SetSessionMode(_ context.Context, p acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	r.calls = append(r.calls, "mode="+string(p.ModeId))
	return acp.SetSessionModeResponse{}, nil
}

func (r *recordingConfigurer) SetSessionConfigOption(_ context.Context, p acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	r.calls = append(r.calls, string(p.ValueId.ConfigId)+"="+string(p.ValueId.Value))
	return acp.SetSessionConfigOptionResponse{}, nil
}

func option(id string, cat acp.SessionConfigOptionCategory, current string, values ...[2]string) acp.SessionConfigOption {
	opts := acp.SessionConfigSelectOptionsUngrouped{}
	for _, v := range values {
		opts = append(opts, acp.SessionConfigSelectOption{Value: acp.SessionConfigValueId(v[0]), Name: v[1]})
	}
	return acp.SessionConfigOption{Select: &acp.SessionConfigOptionSelect{Id: acp.SessionConfigId(id), Category: &cat,
		CurrentValue: acp.SessionConfigValueId(current), Options: acp.SessionConfigSelectOptions{Ungrouped: &opts}, Type: "select"}}
}

// The reasoning level is selected through the agent's thought_level option, by value or display
// name; an agent without one, or without the level, keeps its own and the caller is told.
func TestConfigureThoughtLevel(t *testing.T) {
	ctx := context.Background()
	st := SessionState{Options: []acp.SessionConfigOption{option("reasoning_effort", acp.SessionConfigOptionCategoryThoughtLevel, "medium",
		[2]string{"low", "Low"}, [2]string{"medium", "Medium"}, [2]string{"xhigh", "Extra high"})}}
	r := &recordingConfigurer{}
	for _, want := range []string{"low", "Extra high", "medium"} {
		if _, err := Configure(ctx, r, "s", st, ThoughtLevelSetting, want); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(r.calls, ",") != "reasoning_effort=low,reasoning_effort=xhigh" {
		t.Fatalf("calls: %v", r.calls)
	}
	if _, err := Configure(ctx, r, "s", st, ThoughtLevelSetting, "ultra"); err == nil || !strings.Contains(err.Error(), `thought_level "ultra" is not one the agent offers [low medium xhigh]`) {
		t.Fatalf("unknown level: %v", err)
	}
	if _, err := Configure(ctx, r, "s", SessionState{}, ThoughtLevelSetting, "low"); err == nil || !strings.Contains(err.Error(), "offers no thought_level option") {
		t.Fatalf("no option: %v", err)
	}
	if _, err := Configure(ctx, r, "s", st, ThoughtLevelSetting, ""); err != nil || len(r.calls) != 2 {
		t.Fatalf("empty: %v %v", err, r.calls)
	}
}

// Selecting a model can change the other options (another model offers other reasoning levels):
// the state Configure returns is the agent's answer, and the next selection goes by it.
func TestConfigureFollowsTheAgentsOptions(t *testing.T) {
	ctx := context.Background()
	st := SessionState{Options: []acp.SessionConfigOption{
		option("model", acp.SessionConfigOptionCategoryModel, "small", [2]string{"small", "Small"}, [2]string{"big", "Big"}),
		option("effort", acp.SessionConfigOptionCategoryThoughtLevel, "low", [2]string{"low", "Low"})}}
	r := &answeringConfigurer{after: []acp.SessionConfigOption{
		option("model", acp.SessionConfigOptionCategoryModel, "big", [2]string{"small", "Small"}, [2]string{"big", "Big"}),
		option("effort", acp.SessionConfigOptionCategoryThoughtLevel, "low", [2]string{"low", "Low"}, [2]string{"xhigh", "Extra high"})}}
	st, err := Configure(ctx, r, "s", st, ModelSetting, "big")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Configure(ctx, r, "s", st, ThoughtLevelSetting, "xhigh"); err != nil || strings.Join(r.calls, ",") != "model=big,effort=xhigh" {
		t.Fatalf("after the model: %v %v", err, r.calls)
	}
	// A mode change is remembered too: setting it again does nothing.
	ms := SessionState{Modes: &acp.SessionModeState{CurrentModeId: "a", AvailableModes: []acp.SessionMode{{Id: "a"}, {Id: "b"}}}}
	rc := &recordingConfigurer{}
	ms, _ = Configure(ctx, rc, "s", ms, ModeSetting, "b")
	_, _ = Configure(ctx, rc, "s", ms, ModeSetting, "b")
	if strings.Join(rc.calls, ",") != "mode=b" || ms.Modes.CurrentModeId != "b" {
		t.Fatalf("mode: %v %v", rc.calls, ms.Modes.CurrentModeId)
	}
}

type answeringConfigurer struct {
	recordingConfigurer
	after []acp.SessionConfigOption
}

func (a *answeringConfigurer) SetSessionConfigOption(ctx context.Context, p acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	_, _ = a.recordingConfigurer.SetSessionConfigOption(ctx, p)
	return acp.SetSessionConfigOptionResponse{ConfigOptions: a.after}, nil
}

// Options of both protocol versions are read alike: v2 names the id configId; a group's choices
// count as the option's; an unknown type is left out.
func TestParseOptions(t *testing.T) {
	got, err := ParseOptions([]byte(`[
		{"id":"model","name":"Model","category":"model","type":"select","currentValue":"a","options":[{"name":"G","group":"g","options":[{"value":"a","name":"A"},{"value":"b","name":"B"}]}]},
		{"configId":"web","name":"Web","type":"boolean","currentValue":true},
		{"id":"x","type":"slider","currentValue":3}]`))
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if o := got[0]; o.Current != "a" || len(o.Values) != 2 || o.Values[1] != (ConfigValue{"b", "B"}) {
		t.Fatalf("select: %+v", o)
	}
	if o := got[1]; o.ID != "web" || !o.Boolean || o.Current != "true" {
		t.Fatalf("boolean: %+v", o)
	}
}

type switchConfigurer struct {
	recordingConfigurer
	sent []acp.SetSessionConfigOptionRequest
}

func (c *switchConfigurer) SetSessionConfigOption(_ context.Context, p acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	c.sent = append(c.sent, p)
	return acp.SetSessionConfigOptionResponse{}, nil
}

// A switch is set with true and false, sent as a boolean, and remembered.
func TestConfigureSwitch(t *testing.T) {
	st := SessionState{Options: []acp.SessionConfigOption{{Boolean: &acp.SessionConfigOptionBoolean{Id: "web", Name: "Web", Type: "boolean"}}}}
	set := Setting{Name: "web search", ID: "web"}
	c := &switchConfigurer{}
	st, err := Configure(context.Background(), c, "s", st, set, "true")
	if err != nil || len(c.sent) != 1 || c.sent[0].Boolean == nil || !c.sent[0].Boolean.Value {
		t.Fatalf("%+v %v", c.sent, err)
	}
	if _, err = Configure(context.Background(), c, "s", st, set, "true"); err != nil || len(c.sent) != 1 {
		t.Fatalf("set again: %+v %v", c.sent, err)
	}
	if _, err = Configure(context.Background(), c, "s", st, set, "often"); err == nil {
		t.Fatal("a switch took a word")
	}
}
