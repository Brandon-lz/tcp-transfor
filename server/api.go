package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Brandon-lz/tcp-transfor/server/config"
	toclient "github.com/Brandon-lz/tcp-transfor/server/to_client"
)

// defaultUIPort 是状态接口的默认端口
const defaultUIPort = 38081

func uiPort() int {
	if config.Config.UIPort > 0 {
		return config.Config.UIPort
	}
	return defaultUIPort
}

// StatusResp 是 /api/clients 的响应体
type StatusResp struct {
	ServerPort int                   `json:"server-port"`
	Count      int                   `json:"count"`
	Clients    []toclient.ClientView `json:"clients"`
	Banned     []toclient.BanView    `json:"banned"`
}

// kickReq 是 POST /api/kick 的请求体
type kickReq struct {
	Name string `json:"name"`          // 客户端名
	Soft bool   `json:"soft"`          // true=只断当前会话，不封禁
	For  string `json:"for,omitempty"` // 封禁时长(time.ParseDuration)，空=永久
}

// kickResp 是 POST /api/kick 的响应体
type kickResp struct {
	Code      int    `json:"code"`
	Msg       string `json:"msg"`
	Name      string `json:"name"`
	WasOnline bool   `json:"was-online"`
	Banned    bool   `json:"banned"`
	Until     string `json:"until,omitempty"`
}

// unbanReq / unbanResp 是 POST /api/unban 的请求与响应
type unbanReq struct {
	Name string `json:"name"`
}

type unbanResp struct {
	Code      int    `json:"code"`
	Msg       string `json:"msg"`
	Name      string `json:"name"`
	WasBanned bool   `json:"was-banned"`
}

// startStatusAPI 启动管理接口，只监听回环地址，供 `server clients` / `server kick`
// 等子命令（或本机 curl）使用。远程查看/踢人请用 SSH 端口转发。
func startStatusAPI() {
	addr := fmt.Sprintf("127.0.0.1:%d", uiPort())

	mux := http.NewServeMux()
	mux.HandleFunc("/api/clients", func(w http.ResponseWriter, r *http.Request) {
		clients := toclient.SnapshotClients()
		writeJSON(w, http.StatusOK, StatusResp{
			ServerPort: config.Config.Port,
			Count:      len(clients),
			Clients:    clients,
			Banned:     toclient.SnapshotBans(),
		})
	})
	mux.HandleFunc("/api/kick", handleKick)
	mux.HandleFunc("/api/unban", handleUnban)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("status api listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil {
			log.Printf("status api stopped: %v", err)
		}
	}()
}

// handleKick 处理踢人下线请求。
func handleKick(w http.ResponseWriter, r *http.Request) {
	if !checkManageRequest(w, r) {
		return
	}
	var req kickReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, kickResp{Code: 400, Msg: "请求体不是合法 JSON: " + err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, kickResp{Code: 400, Msg: "name 不能为空"})
		return
	}

	var dur time.Duration
	if req.For != "" {
		d, err := time.ParseDuration(req.For)
		if err != nil || d <= 0 {
			writeJSON(w, http.StatusBadRequest, kickResp{Code: 400, Msg: fmt.Sprintf("for 格式不对（示例 30m、2h）: %q", req.For)})
			return
		}
		dur = d
	}

	res := toclient.KickClient(req.Name, req.Soft, dur)
	msg := "已断开 " + req.Name + " 的当前会话（未封禁，客户端约 2 秒后会自动重连）"
	if !req.Soft {
		if res.WasOnline {
			msg = "已把 " + req.Name + " 踢下线并加入黑名单"
		} else {
			msg = req.Name + " 当前不在线，已加入黑名单"
		}
		if res.UntilStr == "permanent" {
			msg += "（永久，解除: server unban " + req.Name + "）"
		} else {
			msg += "（直到 " + res.UntilStr + "）"
		}
	}
	log.Printf("[kick] %s", msg)
	writeJSON(w, http.StatusOK, kickResp{
		Code:      0,
		Msg:       msg,
		Name:      res.Name,
		WasOnline: res.WasOnline,
		Banned:    res.Banned,
		Until:     res.UntilStr,
	})
}

// handleUnban 解除对一个客户端名的封禁。
func handleUnban(w http.ResponseWriter, r *http.Request) {
	if !checkManageRequest(w, r) {
		return
	}
	var req unbanReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, unbanResp{Code: 400, Msg: "请求体不是合法 JSON: " + err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, unbanResp{Code: 400, Msg: "name 不能为空"})
		return
	}

	was := toclient.UnbanClient(req.Name)
	msg := req.Name + " 不在黑名单里"
	if was {
		msg = "已解除 " + req.Name + " 的封禁，客户端会自动重连（约 2 秒）"
	}
	log.Printf("[unban] %s", msg)
	writeJSON(w, http.StatusOK, unbanResp{Code: 0, Msg: msg, Name: req.Name, WasBanned: was})
}

// checkManageRequest 校验管理类请求：必须是 POST + application/json。
// 接口只监听回环地址，但本机浏览器里的恶意页面同样能打 127.0.0.1；
// 要求 application/json 会让跨域请求先走 CORS 预检，而这里不返回 CORS 头，
// 预检必然失败，从而挡住 CSRF。返回 false 时已经写好响应。
func checkManageRequest(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"code": 405, "msg": "只支持 POST"})
		return false
	}
	if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"code": 415, "msg": "Content-Type 必须是 application/json"})
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
