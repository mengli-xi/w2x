package definition

import (
	"context"
	"reflect"
	"testing"

	"w2x/internal/protocol"
)

// TestOnlineConfigAdmissionPrecedesEffects 覆盖身份或能力失败时，在线入口不发布 canonical 或调用物化器。
func TestOnlineConfigAdmissionPrecedesEffects(t *testing.T) {
	for _, reason := range []string{"API_IDENTITY_MISMATCH", "WHISTLE_CAPABILITY_DRIFT"} {
		for _, operation := range []string{"rules", "values", "record-rules", "record-values", "reset", "rebuild"} {
			t.Run(reason+"/"+operation, func(t *testing.T) {
				h := newHarness(t, runningState())
				ctx := context.Background()
				record := "login"
				if operation == "record-rules" || operation == "record-values" || operation == "reset" {
					h.mustCreateRecord(record)
					h.startRound(t, record)
				}
				beforeSession, err := h.store.ReadSessionCurrent(testSessionID)
				if err != nil {
					t.Fatal(err)
				}
				beforeRecord, err := h.store.ReadRecordCurrent(testSessionID, record)
				if err != nil {
					t.Fatal(err)
				}
				h.materializer.calls = nil
				h.runtime.healthCalls = 0
				h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY", "Runtime admission failed", protocol.Object{"reasonCode": reason})
				switch operation {
				case "rules":
					_, _, err = h.useCase.AddRule(ctx, AddRuleInput{Name: "base", Rule: "* statusCode://419"})
				case "values":
					value := "test"
					_, _, err = h.useCase.AddValue(ctx, AddValueInput{Name: "body", Content: ValueInput{Value: &value}})
				case "record-rules":
					_, _, err = h.useCase.AddRule(ctx, AddRuleInput{Name: "base", Rule: "* statusCode://419", RecordName: &record})
				case "record-values":
					value := "test"
					_, _, err = h.useCase.AddValue(ctx, AddValueInput{Name: "body", Content: ValueInput{Value: &value}, RecordName: &record})
				case "reset":
					_, _, err = h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: record})
				case "rebuild":
					_, _, err = h.useCase.RebuildRules(ctx)
				}
				assertCode(t, err, "SESSION_RUNNING_UNHEALTHY")
				if h.runtime.healthCalls != 1 || len(h.materializer.calls) != 0 {
					t.Fatalf("health=%d effects=%v", h.runtime.healthCalls, h.materializer.calls)
				}
				afterSession, err := h.store.ReadSessionCurrent(testSessionID)
				if err != nil {
					t.Fatal(err)
				}
				afterRecord, err := h.store.ReadRecordCurrent(testSessionID, record)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(beforeSession, afterSession) || !reflect.DeepEqual(beforeRecord, afterRecord) {
					t.Fatal("canonical changed after rejected admission")
				}
			})
		}
	}
}

// TestOfflineConfigDoesNotProbeRuntime 保留离线 Session 与 idle Record 的本地编辑能力。
func TestOfflineConfigDoesNotProbeRuntime(t *testing.T) {
	for _, idleRecord := range []bool{false, true} {
		h := newHarness(t, stoppedState())
		var record *string
		if idleRecord {
			h = newHarness(t, runningState())
			h.mustCreateRecord("login")
			name := "login"
			record = &name
		}
		h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY", "unavailable", nil)
		if _, _, err := h.useCase.AddRule(context.Background(), AddRuleInput{Name: "base", Rule: "* statusCode://419", RecordName: record}); err != nil {
			t.Fatal(err)
		}
		if h.runtime.healthCalls != 0 {
			t.Fatalf("offline health calls=%d", h.runtime.healthCalls)
		}
		h.requireNoMaterialization()
	}
}
