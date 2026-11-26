package toclient

import (
	"log"
	"sort"
	"sync"
	"time"
)

// 黑名单：`server kick` 默认会把名字写进来，客户端重连时直接拒绝，
// 直到 `server unban <name>` 或封禁到期。
//
// 只存在内存里：重启 server 后封禁失效（此时客户端本来也会重连）。
var (
	banMu    sync.Mutex
	banSet   = make(map[string]time.Time) // name -> 解封时间，零值表示永久
	banLogAt = make(map[string]time.Time) // name -> 上次打拒绝日志的时间（节流用）
)

// banLogInterval：被封禁的客户端大约每 2 秒重连一次，
// 拒绝日志按这个间隔节流，否则 sys.log 会被刷爆。
const banLogInterval = time.Minute

// BanView 是封禁名单的快照，给 `server clients` 展示
type BanView struct {
	Name      string `json:"name"`
	Until     string `json:"until,omitempty"`     // RFC3339，空表示永久
	Remaining string `json:"remaining,omitempty"` // 人类可读的剩余时长
}

// BanClient 封禁一个客户端名。dur <= 0 表示永久封禁。
// 返回解封时间，零值表示永久。
func BanClient(name string, dur time.Duration) time.Time {
	var until time.Time
	if dur > 0 {
		until = time.Now().Add(dur)
	}
	banMu.Lock()
	banSet[name] = until
	banMu.Unlock()
	return until
}

// UnbanClient 解除封禁，返回之前是否处于封禁状态
func UnbanClient(name string) bool {
	banMu.Lock()
	_, ok := banSet[name]
	delete(banSet, name)
	delete(banLogAt, name)
	banMu.Unlock()
	return ok
}

// IsBanned 查询客户端名的封禁状态，顺便清理已过期的条目
func IsBanned(name string) (bool, time.Time) {
	banMu.Lock()
	defer banMu.Unlock()
	until, ok := banSet[name]
	if !ok {
		return false, time.Time{}
	}
	if !until.IsZero() && time.Now().After(until) {
		delete(banSet, name)
		delete(banLogAt, name)
		return false, time.Time{}
	}
	return true, until
}

// SnapshotBans 返回封禁名单（按名字排序，已过期的顺手清掉）
func SnapshotBans() []BanView {
	now := time.Now()
	banMu.Lock()
	out := make([]BanView, 0, len(banSet))
	for name, until := range banSet {
		if !until.IsZero() && now.After(until) {
			delete(banSet, name)
			delete(banLogAt, name)
			continue
		}
		v := BanView{Name: name}
		if !until.IsZero() {
			v.Until = until.Format(time.RFC3339)
			v.Remaining = until.Sub(now).Truncate(time.Second).String()
		}
		out = append(out, v)
	}
	banMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// logBanReject 记录一次被拒绝的封禁重连（按 banLogInterval 节流）
func logBanReject(name, remote string, until time.Time) {
	banMu.Lock()
	if last, ok := banLogAt[name]; ok && time.Since(last) < banLogInterval {
		banMu.Unlock()
		return
	}
	banLogAt[name] = time.Now()
	banMu.Unlock()

	if until.IsZero() {
		log.Printf("[ban] reject client %s from %s (permanent ban, use `server unban %s` to release)", name, remote, name)
		return
	}
	log.Printf("[ban] reject client %s from %s (banned until %s)", name, remote, until.Format(time.RFC3339))
}
