package create

import (
	"context"
	"os"
	"reflect"

	"w2x/internal/config/managed"
	"w2x/internal/config/origin"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/control"
)

// resolveProfiles 在任何创建 effect 之前读取并解析整个输入；只读 rename 发布的文件快照。
// 不枚举无关文件，坏的被选文件必须失败，不能把 unsafe 当作不存在而继续回退。
func resolveProfiles(ctx context.Context, home string, selectors []string, noDefault bool) (*session.ProfileSelection, store.InitialContent, error) {
	// 没有任何选择时连目录查找都不需要，不能让被明确跳过的 default 路径阻止创建。
	if len(selectors) == 0 && noDefault {
		return readProfiles(nil, selectors, noDefault)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, store.InitialContent{}, protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeProfileIO, "Profile working directory is unavailable", nil)
	}
	files, err := profile.New(ctx, home, cwd)
	if err != nil {
		return nil, store.InitialContent{}, err
	}
	return readProfiles(files, selectors, noDefault)
}

// readProfiles 将文件快照聚合为可信的注入计划；同层序号全局唯一，Value 冲突整批失败。
func readProfiles(files *profile.Store, selectors []string, noDefault bool) (*session.ProfileSelection, store.InitialContent, error) {
	selected := &session.ProfileSelection{Selectors: append([]string{}, selectors...), NoDefault: noDefault, Profiles: []session.ProfileInfo{}}
	seed := store.InitialContent{Rules: rules.Set{Rules: []rules.Rule{}}, Values: values.Set{Values: []values.Value{}}}
	seen := map[string]bool{}
	valueOrigins := map[string]string{}
	sources := []values.Source{}
	appendSnapshot := func(s profile.Snapshot, layer rules.Layer) error {
		if seen[s.Ref.String()] {
			return profileOptionsError("A profile is selected more than once, including automatic defaults", s.Ref.String())
		}
		seen[s.Ref.String()] = true
		source := origin.Profile{Level: s.Ref.Level, Name: s.Ref.Name, Layer: string(layer)}
		selected.Profiles = append(selected.Profiles, session.ProfileInfo{Level: source.Level, Name: source.Name, Layer: source.Layer, Path: s.Path, Digest: s.Digest})
		for _, r := range s.Content.Rules {
			// 同层的 sequence 统一从一递增：先 CLI profile 顺序，再文件数组顺序；priority 先于它比较。
			seed.Rules.LastSequence++
			seed.Rules.Rules = append(seed.Rules.Rules, rules.Rule{Origin: source, Name: s.Ref.Level + "." + s.Ref.Name + "." + r.Name, Value: r.Value, Priority: r.Priority, Sequence: seed.Rules.LastSequence})
		}
		for n, v := range s.Content.Values {
			if first, exists := valueOrigins[n]; exists {
				return protocol.NewError(protocol.CategoryUsage, "SESSION_PROFILE_VALUE_CONFLICT", "Profiles contain the same Value name", protocol.Object{"name": n, "profiles": []string{first, s.Ref.String()}})
			}
			valueOrigins[n] = s.Ref.String()
			sources = append(sources, values.Source{Origin: source, Name: n, Value: v, UpdatedAt: "1970-01-01T00:00:00.000Z"})
		}
		return nil
	}
	for _, raw := range selectors {

		ref, err := files.Dirs.ResolveSelector(raw)
		if err != nil {
			return nil, seed, err
		}
		snapshot, err := files.Read(ref)
		if err != nil {
			return nil, seed, err
		}
		if err := appendSnapshot(snapshot, rules.LayerProfile); err != nil {
			return nil, seed, err
		}
	}
	if !noDefault {
		for _, level := range []string{"project", "global"} {
			s, err := files.Read(discovery.Ref{Level: level, Name: "default"})
			if profileMissing(err) {
				continue
			}
			if err != nil {
				return nil, seed, err
			}
			layer := rules.LayerProjectDefault
			if level == "global" {
				layer = rules.LayerGlobalDefault
			}
			if err := appendSnapshot(s, layer); err != nil {
				return nil, seed, err
			}
		}
	}
	var err error
	seed.Rules, err = rules.CheckLimits(seed.Rules)
	if err != nil {
		return nil, seed, err
	}
	seed.Values, err = values.NewSet(sources)
	if err != nil {
		return nil, seed, err
	}
	body, err := managed.RenderSessionBody(seed.Rules, seed.Values)
	if err != nil {
		return nil, seed, err
	}
	if failure := control.CheckManagedListForm(control.ManagedSessionListName, body); failure != nil {
		return nil, seed, protocol.NewError(protocol.CategoryUsage, "RULE_LIMIT_EXCEEDED", "Injected managed rules exceed the encoded request limit", protocol.Object{"limit": failure.Limit, "maximum": failure.Maximum, "actual": failure.Actual})
	}
	// 空的旧默认输入继续使用已交付 digest，避免升级后无法重试无 profile 的旧 creating。
	if len(selectors) == 0 && !noDefault && len(selected.Profiles) == 0 {
		selected = nil
	}
	return selected, seed, nil
}

func profileMissing(err error) bool {
	return err != nil && protocol.FromError(err) != nil && protocol.FromError(err).Code == protocol.CodeProfileNotFound
}
func profileOptionsError(message, selector string) error {
	return protocol.NewError(protocol.CategoryUsage, "SESSION_PROFILE_OPTIONS_CONFLICT", message, protocol.Object{"profile": selector})
}

// loadProfiles 只为新创建读取源文件；已有 creating 一律留给持锁恢复，不访问 profile 查找器。
func (u *UseCase) loadProfiles(ctx context.Context, input Input, validated *validatedInput) error {
	record, err := u.deps.Repository.ReadNameRecord(input.Name)
	if err != nil {
		return err
	}
	if record != nil {
		state, err := u.deps.Repository.ReadState(record.SessionID)
		if err != nil {
			return err
		}
		if state != nil {
			validated.profilesSkipped = true
			if state.Lifecycle() == session.StatusCreating {
				validated.retryID = record.SessionID
			}
			return nil
		}
		if record.Phase == session.NamePhaseReserved {
			snapshot, err := u.deps.Repository.ReadCreationSnapshot(record.SessionID)
			if err != nil {
				return err
			}
			if snapshot != nil {
				validated.retryID = record.SessionID
				return useCreationSnapshot(validated, *snapshot, record.SessionID, record.CreationOperationID)
			}
		}
	}
	selection, seed, err := u.deps.Profiles(ctx, input.Profiles, input.NoDefaultProfile)
	if err != nil {
		return err
	}
	validated.profiles, validated.seed = selection, seed
	// digest 在纯输入预检时已固定；文件发现与正文不再改变输入身份。
	return nil
}

func useCreationSnapshot(input *validatedInput, snapshot session.CreationSnapshot, id, operationID string) error {
	if snapshot.SessionID != id || snapshot.OperationID != operationID || snapshot.Name != input.name {
		return snapshotRecoveryError(id, input.name, "CREATION_SNAPSHOT_INVALID")
	}
	if snapshot.InputDigest != input.digest {
		return operationalError(CodeNewRetryConflict, "An interrupted creation for this name used different options", protocol.Object{"sessionId": id, "name": input.name})
	}
	input.snapshot = &snapshot
	input.profiles = &snapshot.Profiles
	input.seed = store.InitialContent{Rules: snapshot.Rules, Values: snapshot.Values}
	return nil
}

func (r *runner) useSnapshot(s session.CreationSnapshot, id, operationID string) error {
	return useCreationSnapshot(&r.input, s, id, operationID)
}

// restoreCreatingSnapshot 在 name 锁下复核完整快照引用，早于 candidate 清理或任何恢复 effect。
func (r *runner) restoreCreatingSnapshot(state *session.CreatingState) error {
	if state.Operation.Profiles == nil {
		// 已交付旧版本没有注入，不能因为工作目录后来出现 default 而改变它的 retry。
		r.input.profiles = nil
		r.input.snapshot = nil
		r.input.seed = store.InitialContent{Rules: rules.Set{Rules: []rules.Rule{}}, Values: values.Set{Values: []values.Value{}}}
		return nil
	}
	if state.Operation.ProfileSnapshot == nil {
		return snapshotRecoveryError(state.ID, state.Name, "CREATION_SNAPSHOT_MISSING")
	}
	snapshot, err := r.deps.Repository.ReadCreationSnapshot(state.ID)
	if err != nil {
		return snapshotRecoveryError(state.ID, state.Name, "CREATION_SNAPSHOT_INVALID")
	}
	if snapshot == nil {
		return snapshotRecoveryError(state.ID, state.Name, "CREATION_SNAPSHOT_MISSING")
	}
	_, ref, err := session.EncodeCreationSnapshot(*snapshot)
	if err != nil || ref != *state.Operation.ProfileSnapshot || snapshot.InputDigest != state.Operation.NormalizedOptionsDigest || snapshot.OperationID != state.Operation.OperationID || snapshot.Name != state.Name || !reflect.DeepEqual(snapshot.Profiles, *state.Operation.Profiles) {
		return snapshotRecoveryError(state.ID, state.Name, "CREATION_SNAPSHOT_INVALID")
	}
	return r.useSnapshot(*snapshot, state.ID, state.Operation.OperationID)
}

func snapshotRecoveryError(id, name, reason string) error {
	return operationalError(CodeNeedsRecovery, "Interrupted creation has no trustworthy frozen profile snapshot; retain the session and recover or kill it explicitly", protocol.Object{"sessionId": id, "name": name, "origin": "new", "stage": stagePrepareState, "reasonCode": reason, "stateRetained": true, "recoveryRequired": true})
}
