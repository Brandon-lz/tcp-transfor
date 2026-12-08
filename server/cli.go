package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Brandon-lz/tcp-transfor/server/config"
)

// runClientsCmd 是 `server clients` 子命令：向本机状态接口取一次在线客户端列表并打印。
func runClientsCmd(args []string) int {
	fs := flag.NewFlagSet("clients", flag.ContinueOnError)
	addr := fs.String("addr", "", "状态接口地址，默认 127.0.0.1:<ui-port>")
	asJSON := fs.Bool("json", false, "直接输出原始 JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	// LoadConfig 会往 stdout 打配置内容，先把它挪到 stderr，避免污染表格输出。
	// 只有没给 -addr 时才需要读配置；配置缺失也不该让命令直接崩掉。
	target := *addr
	if target == "" {
		target = fmt.Sprintf("127.0.0.1:%d", loadUIPort())
	}

	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Get("http://" + target + "/api/clients")
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接状态接口失败: %v\n", err)
		fmt.Fprintf(os.Stderr, "确认 server 正在运行，且 config.toml 的 ui-port（当前 %d）没被改过\n", uiPort())
		return 1
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取响应失败: %v\n", err)
		return 1
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "状态接口返回 %d: %s\n", resp.StatusCode, string(body))
		return 1
	}

	if *asJSON {
		fmt.Println(string(body))
		return 0
	}

	var st StatusResp
	if err := json.Unmarshal(body, &st); err != nil {
		fmt.Fprintf(os.Stderr, "解析响应失败: %v\n", err)
		return 1
	}
	printClientsTable(st)
	return 0
}

// loadUIPort 读取 config.toml 里的 ui-port；读不到就回退默认端口，不 panic。
func loadUIPort() (port int) {
	savedStdout := os.Stdout
	os.Stdout = os.Stderr
	defer func() {
		os.Stdout = savedStdout
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "读取 config.toml 失败(%v)，使用默认端口 %d\n", r, defaultUIPort)
			port = defaultUIPort
		}
	}()
	config.LoadConfig()
	return uiPort()
}

func printClientsTable(st StatusResp) {
	fmt.Printf("服务端口: %d\n", st.ServerPort)
	fmt.Printf("在线客户端: %d\n\n", st.Count)
	if st.Count == 0 {
		fmt.Println("(当前没有客户端在线)")
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CLIENT	REMOTE	LISTEN	->	LOCAL-TARGET")
		for _, c := range st.Clients {
			if len(c.Map) == 0 {
				fmt.Fprintf(tw, "%s	%s	-	-	-\n", c.Name, c.RemoteAddr)
				continue
			}
			for i, m := range c.Map {
				name, remote := "", ""
				if i == 0 {
					name, remote = c.Name, c.RemoteAddr
				}
				host := m.LocalHost
				if host == "" {
					host = "127.0.0.1"
				}
				fmt.Fprintf(tw, "%s	%s	:%d	->	%s:%d\n", name, remote, m.ServerPort, host, m.LocalPort)
			}
		}
		_ = tw.Flush()
	}

	if len(st.Banned) == 0 {
		return
	}
	fmt.Printf("\n黑名单（server unban <name> 解除）: %d\n", len(st.Banned))
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME	UNTIL	REMAINING")
	for _, b := range st.Banned {
		until, remaining := b.Until, b.Remaining
		if until == "" {
			until, remaining = "永久", "-"
		}
		fmt.Fprintf(tw, "%s	%s	%s\n", b.Name, until, remaining)
	}
	_ = tw.Flush()
}

// apiTarget 返回管理接口地址：显式 -addr 优先，否则读 config.toml 的 ui-port
func apiTarget(addr string) string {
	if addr != "" {
		return addr
	}
	return fmt.Sprintf("127.0.0.1:%d", loadUIPort())
}

// callAPI 调一次管理接口，返回响应体和状态码
func callAPI(addr, path, payload string) ([]byte, int, error) {
	req, err := http.NewRequest(http.MethodPost, "http://"+apiTarget(addr)+path, strings.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// runKickCmd 是 `server kick` 子命令：把一个客户端踢下线。
func runKickCmd(args []string) int {
	fs := flag.NewFlagSet("kick", flag.ContinueOnError)
	addr := fs.String("addr", "", "管理接口地址，默认 127.0.0.1:<ui-port>")
	soft := fs.Bool("soft", false, "只断开当前会话，不封禁（客户端约 2 秒后会自动重连）")
	forDur := fs.String("for", "", "封禁时长，如 30m、2h；留空表示永久封禁")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintf(os.Stderr, "用法: server kick [-soft] [-for 30m] [-addr 127.0.0.1:38081] <客户端名>\n")
		return 2
	}
	name := rest[0]

	payload, err := json.Marshal(kickReq{Name: name, Soft: *soft, For: *forDur})
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造请求失败: %v\n", err)
		return 1
	}
	body, code, err := callAPI(*addr, "/api/kick", string(payload))
	if err != nil {
		fmt.Fprintf(os.Stderr, "调用管理接口失败: %v\n", err)
		fmt.Fprintf(os.Stderr, "确认 server 正在运行，且 config.toml 的 ui-port（当前 %d）没被改过\n", uiPort())
		return 1
	}

	var r kickResp
	if err := json.Unmarshal(body, &r); err != nil {
		fmt.Fprintf(os.Stderr, "解析响应失败(HTTP %d): %s\n", code, string(body))
		return 1
	}
	if code != http.StatusOK || r.Code != 0 {
		fmt.Fprintf(os.Stderr, "%s\n", r.Msg)
		return 1
	}
	fmt.Println(r.Msg)
	return 0
}

// runUnbanCmd 是 `server unban` 子命令：解除对一个客户端的封禁。
func runUnbanCmd(args []string) int {
	fs := flag.NewFlagSet("unban", flag.ContinueOnError)
	addr := fs.String("addr", "", "管理接口地址，默认 127.0.0.1:<ui-port>")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintf(os.Stderr, "用法: server unban [-addr 127.0.0.1:38081] <客户端名>\n")
		return 2
	}
	name := rest[0]

	payload, err := json.Marshal(unbanReq{Name: name})
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造请求失败: %v\n", err)
		return 1
	}
	body, code, err := callAPI(*addr, "/api/unban", string(payload))
	if err != nil {
		fmt.Fprintf(os.Stderr, "调用管理接口失败: %v\n", err)
		fmt.Fprintf(os.Stderr, "确认 server 正在运行，且 config.toml 的 ui-port（当前 %d）没被改过\n", uiPort())
		return 1
	}

	var r unbanResp
	if err := json.Unmarshal(body, &r); err != nil {
		fmt.Fprintf(os.Stderr, "解析响应失败(HTTP %d): %s\n", code, string(body))
		return 1
	}
	if code != http.StatusOK || r.Code != 0 {
		fmt.Fprintf(os.Stderr, "%s\n", r.Msg)
		return 1
	}
	fmt.Println(r.Msg)
	return 0
}
