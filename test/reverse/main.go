// 基础版实现
package main

import (
	"crypto/rand"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
)

func main() {
	target := "http://localhost:11434" // 目标后端地址
	targetURL, _ := url.Parse(target)

	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	//支持HTTP/HTTPS协议自动转发
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// 请求头注入跟踪ID（生产环境必备）
		r.Header.Set("X-Request-ID", generateUUID())
		proxy.ServeHTTP(w, r)
	})

	log.Println("代理服务已启动 :8081")
	log.Fatal(http.ListenAndServe(":8081", nil))
}

// 自定义UUID生成函数
func generateUUID() string {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	if err != nil {
		return ""
	}
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
	return uuid
}
