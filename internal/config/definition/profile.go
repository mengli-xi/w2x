package definition

import (
	"context"

	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/profile"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

// ExportSessionProfile 返回 Session scope 的一致快照，不导出 Record，不物化或修改 Rules/Values。
// Session 锁在返回前释放，调用方随后才能获取目标 profile 锁，避免跨资源嵌套锁序。
func (u *UseCase) ExportSessionProfile(ctx context.Context) (profile.Content, []protocol.Warning, error) {
	var content profile.Content
	warnings, err := u.withMutation(ctx, lock.OperationProfileMutate, func(_ context.Context, current *mutation) error {
		if err := admitSession(current.state); err != nil {
			return err
		}
		loaded, err := u.loadContent(current.state, "")
		if err != nil {
			return err
		}
		// 只按来源过滤，不能按名字猜测：Session 可以自己命名 global.* 规则。
		ownRules := rules.Set{LastSequence: loaded.rules.LastSequence}
		ownValues := values.Set{}
		for _, r := range loaded.rules.Rules {
			if r.Origin.IsZero() {
				ownRules.Rules = append(ownRules.Rules, r)
			}
		}
		for _, v := range loaded.values.Values {
			if v.Origin.IsZero() {
				ownValues.Values = append(ownValues.Values, v)
			}
		}
		content = profile.FromSets(ownRules, ownValues)
		return nil
	})
	if err != nil {
		return profile.Content{}, nil, err
	}
	return content, warnings, nil
}
