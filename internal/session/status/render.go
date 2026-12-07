package status

import (
	"fmt"
	"strings"
	"w2x/internal/session"
)

// Render 用同一份公开 DTO 渲染 text 输出。
//
// text 是 JSON 的等价投影：Agent 可以用它读，也可以让用户直接看。两种 lifecycle 各自渲染自己
// 有的字段；不存在的字段不打印空行，避免读者误以为值缺失是可诊断事实。
func Render(data Data) string {
	switch durable := data.Session.Durable.(type) {
	case RunningDurable:
		return renderRunning(data.Session, durable)
	case StoppedDurable:
		return renderStopped(data.Session, durable)
	default:
		return renderHeader(data.Session)
	}
}

// renderHeader 渲染所有 lifecycle 共有的身份行。
func renderHeader(item Item) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Session: %s (%s)\n", item.Session.Name, item.Session.ID)
	fmt.Fprintf(&builder, "Lifecycle: %s\n", item.Session.Lifecycle)
	var profiles []session.ProfileInfo
	switch d := item.Durable.(type) {
	case RunningDurable:
		profiles = d.Profiles
	case StoppedDurable:
		profiles = d.Profiles
	case CreatingDurable:
		profiles = d.Profiles
	case StartingDurable:
		profiles = d.Profiles
	case StoppingDurable:
		profiles = d.Profiles
	case KillingDurable:
		profiles = d.Profiles
	case RecoveryDurable:
		profiles = d.Profiles
	}
	for _, p := range profiles {
		fmt.Fprintf(&builder, "Profile: %s (layer: %s, digest: %s, path: %s)\n", p.Selector(), p.Layer, p.Digest, p.Path)
	}

	return builder.String()
}

// renderRunning 渲染 running Session。
func renderRunning(item Item, durable RunningDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	health, _ := item.Health.(RunningHealth)
	fmt.Fprintf(&builder, "Health: %s/%s\n", health.Status, health.ProbeScope)
	fmt.Fprintf(&builder, "Whistle: %s (https capture: enabled)\n", health.Version)
	fmt.Fprintf(&builder, "Storage: %s\n", durable.Storage)
	fmt.Fprintf(&builder, "Local control: http://127.0.0.1:%d\n", durable.CurrentRun.Port)
	fmt.Fprintf(&builder, "Request cache: %d (%s)\n",
		durable.LaunchIntent.RequestCache.Size, durable.LaunchIntent.RequestCache.Source)
	fmt.Fprintf(&builder, "Plugins: %s (%d requested)\n",
		durable.LaunchIntent.Plugins.Mode, len(durable.LaunchIntent.Plugins.Requested))
	if durable.Recording != nil {
		fmt.Fprintf(&builder, "Recording: %s (%s, %s)\n",
			durable.Recording.RecordName, durable.Recording.RoundID, durable.Recording.Phase)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	builder.WriteString("LAN proxy URLs:\n")
	if len(durable.CurrentRun.LanURLs) == 0 {
		builder.WriteString("  (none detected)\n")
	} else {
		for _, url := range durable.CurrentRun.LanURLs {
			fmt.Fprintf(&builder, "  %s\n", url)
		}
	}
	return builder.String()
}

// renderStopped 渲染 stopped Session。
//
// 不打印 “https capture: enabled”：stopped 没有 live 观察，不能沿用上一轮的 capability 事实。
func renderStopped(item Item, durable StoppedDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Health: %s/%s\n", NotProbed().Status, NotProbed().ProbeScope)
	fmt.Fprintf(&builder, "Storage: %s\n", durable.Storage)
	fmt.Fprintf(&builder, "Last port: %d\n", durable.LastRun.Port)
	fmt.Fprintf(&builder, "Last run: %s (whistle %s)\n", durable.LastRun.StartedAt, durable.LastRun.WhistleVersion)
	fmt.Fprintf(&builder, "Stopped at: %s\n", durable.LastRun.StoppedAt)
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	builder.WriteString("LAN proxy URLs (last run):\n")
	if len(durable.LastRun.LanURLs) == 0 {
		builder.WriteString("  (none detected)\n")
	} else {
		for _, url := range durable.LastRun.LanURLs {
			fmt.Fprintf(&builder, "  %s\n", url)
		}
	}
	return builder.String()
}
