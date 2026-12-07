package rules

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/config/definition"
	"w2x/internal/config/rules"
)

func TestPriorityFlagMappingAndUsage(t *testing.T) {
	for _, command := range []string{"add", "update"} {
		for _, record := range []bool{false, true} {
			for _, raw := range []string{"0", "500", "999"} {
				runner := &fakeRunner{mutation: mutationData(command)}
				args := []string{"rules", command, "a", "value", "--priority", raw}
				if record {
					args = append(args, "--record", "login")
				}
				code, _, stderr := runRules(t, runnerDeps(runner), args...)
				if code != 0 {
					t.Fatalf("%v exit=%d %s", args, code, stderr)
				}
				var priority *int
				var recordName *string
				if command == "add" {
					priority = runner.addInput.Priority
					recordName = runner.addInput.RecordName
				} else {
					priority = runner.updateInput.Priority
					recordName = runner.updateInput.RecordName
				}
				if priority == nil || (raw == "0" && *priority != 0) || (raw == "500" && *priority != 500) || (raw == "999" && *priority != 999) {
					t.Fatalf("priority=%v", priority)
				}
				if record && (recordName == nil || *recordName != "login") {
					t.Fatal("record scope lost")
				}
			}
		}
		runner := &fakeRunner{mutation: mutationData(command)}
		code, _, stderr := runRules(t, runnerDeps(runner), "rules", command, "a", "value")
		if code != 0 {
			t.Fatal(stderr)
		}
		if command == "add" && runner.addInput.Priority != nil || command == "update" && runner.updateInput.Priority != nil {
			t.Fatal("omitted priority turned into explicit value")
		}
		for _, raw := range []string{"", "-1", "1000", "1.5", "no", "+1", "0x10", " 1", "999999999999999999999999"} {
			resolved := false
			deps := Deps{Resolve: func(context.Context) (Runner, error) { resolved = true; return runner, nil }}
			code, stdout, stderr := runRules(t, deps, "rules", command, "a", "value", "--priority="+raw)
			if code != 2 || stdout != "" || resolved {
				t.Fatalf("%s %q: code=%d resolved=%t %s", command, raw, code, resolved, stderr)
			}
		}
		code, stdout, stderr := runRules(t, runnerDeps(runner), "rules", command, "--help")
		if code != 0 || stderr != "" || !strings.Contains(stdout, "--priority") || (command == "add" && !strings.Contains(stdout, "500")) {
			t.Fatalf("help: %d %s %s", code, stdout, stderr)
		}
	}
}

func TestRuleItemPriorityAndLayerOutput(t *testing.T) {
	item := definition.RuleItem{Scope: "record", RecordName: "login", Revision: 1, Name: "a", Value: "value", Priority: 0, Layer: rules.LayerRecord}
	runner := &fakeRunner{items: []definition.RuleItem{item}}
	for _, command := range []string{"list", "show"} {
		args := []string{"rules", command}
		if command == "show" {
			args = append(args, "a")
		}
		args = append(args, "--record", "login")
		code, stdout, stderr := runRules(t, runnerDeps(runner), args...)
		if code != 0 || stderr != "" {
			t.Fatalf("%d %s", code, stderr)
		}
		envelope := decodeJSON(t, stdout)
		if envelope["command"].(map[string]any)["dataVersion"] != float64(2) {
			t.Fatal(envelope)
		}
		if !strings.Contains(stdout, `"priority":0`) || !strings.Contains(stdout, `"layer":"record"`) {
			t.Fatal(stdout)
		}
		args = append(args, "--format", "text")
		code, stdout, stderr = runRules(t, runnerDeps(runner), args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Priority: 0") || !strings.Contains(stdout, "Layer: record") {
			t.Fatalf("%d %s %s", code, stdout, stderr)
		}
	}
}
