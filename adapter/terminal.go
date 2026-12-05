package adapter

import (
	"log/slog"

	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

type Mode int

const (
	// Leader 可以回复任何命令.
	Leader Mode = iota + 1
	// Follower 只允许回复指定命令 默认是平台下发的0x9101等指令.
	Follower
)

type Terminal struct {
	// Mode 模式 1:leader 2:follower.
	Mode Mode
	// TargetAddr 目标地址 例如 127.0.0.1:8080.
	TargetAddr string
	// AllowCommands 允许的命令 leader-默认全部 follower-只允许指定命令.
	AllowCommands []consts.JT808CommandType
}

// resolvedTerminal 是预处理后的只读后端配置，在多个 session 间安全共享.
type resolvedTerminal struct {
	mode       Mode
	targetAddr string
	allowSet   map[consts.JT808CommandType]struct{}
}

func (t *resolvedTerminal) allowReply(command consts.JT808CommandType) bool {
	if t.mode == Leader {
		return true
	}
	_, ok := t.allowSet[command]
	return ok
}

func prepareTerminals(terminals []Terminal, globalAllow []consts.JT808CommandType) []resolvedTerminal {
	resolved := make([]resolvedTerminal, 0, len(terminals))
	seen := make(map[string]int, len(terminals))
	for _, t := range terminals {
		if t.TargetAddr == "" {
			continue
		}
		rt := resolveOneTerminal(t, globalAllow)
		if idx, ok := seen[t.TargetAddr]; ok {
			slog.Warn("duplicate terminal target addr, override previous", slog.String("addr", t.TargetAddr))
			resolved[idx] = rt
			continue
		}
		seen[t.TargetAddr] = len(resolved)
		resolved = append(resolved, rt)
	}
	warnTerminalConfig(resolved)
	return resolved
}

func resolveOneTerminal(t Terminal, globalAllow []consts.JT808CommandType) resolvedTerminal {
	mode := t.Mode
	if mode != Leader && mode != Follower {
		slog.Warn("invalid terminal mode, fallback to follower",
			slog.String("addr", t.TargetAddr),
			slog.Int("mode", int(mode)))
		mode = Follower
	}
	rt := resolvedTerminal{mode: mode, targetAddr: t.TargetAddr}
	if mode == Follower {
		rt.allowSet = make(map[consts.JT808CommandType]struct{}, len(t.AllowCommands)+len(globalAllow))
		for _, cmd := range t.AllowCommands {
			rt.allowSet[cmd] = struct{}{}
		}
		for _, cmd := range globalAllow {
			rt.allowSet[cmd] = struct{}{}
		}
	}
	return rt
}

func warnTerminalConfig(resolved []resolvedTerminal) {
	if len(resolved) == 0 {
		slog.Warn("no valid backend terminals configured")
		return
	}
	leaders := 0
	for _, rt := range resolved {
		if rt.mode == Leader {
			leaders++
		}
	}
	if leaders == 0 {
		slog.Warn("no leader terminal configured, device will not receive default replies")
		return
	}
	if leaders > 1 {
		slog.Warn("multiple leader terminals configured, downlink replies may conflict", slog.Int("leaderCount", leaders))
	}
}
