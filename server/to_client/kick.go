package toclient

import (
	"log"
	"time"

	"github.com/Brandon-lz/tcp-transfor/common"
	"github.com/Brandon-lz/tcp-transfor/utils"
)

// KickResult 描述一次踢人操作的结果
type KickResult struct {
	Name      string    `json:"name"`
	WasOnline bool      `json:"was-online"` // 操作前是否在线
	Banned    bool      `json:"banned"`     // 是否加入黑名单
	Until     time.Time `json:"-"`          // 解封时间，零值表示永久
	UntilStr  string    `json:"until,omitempty"`
}

// KickClient 把一个客户端踢下线。
//
//	soft=true   只断开当前会话，客户端 2 秒后会自动重连（用于清掉卡死的会话）。
//	soft=false  断开的同时把名字加入黑名单，重连会被直接拒绝，直到 UnbanClient
//	            或封禁到期（dur<=0 表示永久）。
//
// 客户端不在线也照常封禁，这样可以提前拉黑一个还没上线的客户端。
func KickClient(name string, soft bool, dur time.Duration) KickResult {
	res := KickResult{Name: name}
	if name == "" {
		return res
	}

	// 先封禁再断连：否则客户端可能在清理完到重连之间挤进来
	if !soft {
		until := BanClient(name, dur)
		res.Banned = true
		res.Until = until
		if until.IsZero() {
			res.UntilStr = "permanent"
		} else {
			res.UntilStr = until.Format(time.RFC3339)
		}
	}

	ccm, ok := getCCMByName(name)
	if !ok {
		return res
	}
	res.WasOnline = true

	// 先告诉客户端为什么断（尽力而为），再走和心跳超时完全一致的清理路径：
	// 关主连接、通知所有 listener 退出、从 CCMList 摘掉。
	ccm.ckmu.Lock()
	if !ccm.closed {
		msg := utils.SerilizeData(common.ServerCmd{Type: "kick", Data: "kicked by server admin"})
		if err := common.SendCmd(ccm.ClientConn, msg); err != nil {
			log.Printf("[kick] %s: send kick cmd failed: %v", name, err)
		}
	}
	ccm.ckmu.Unlock()

	reason := "kicked by admin (soft)"
	if res.Banned {
		reason = "kicked by admin (banned)"
	}
	ccm.cleanup(reason)
	return res
}
