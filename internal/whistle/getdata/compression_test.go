package getdata

import (
	"context"
	"net/http"
	"testing"
)

// TestBuildHTTPClientDisablesCompression 断言默认构造的 transport 关闭 HTTP 压缩。
//
// 不依赖网络：只检查 transport 配置。语义上等价于“请求不带 Accept-Encoding: gzip”，
// 但沙箱禁止绑定端口时这条用例仍然能跑。
func TestBuildHTTPClientDisablesCompression(t *testing.T) {
	client := buildHTTPClient(nil)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if !transport.DisableCompression {
		t.Fatal("DisableCompression = false, want true：Whistle 的 sendGzip 会整页压缩，loopback 上只是白费 CPU")
	}
	if transport.Proxy != nil {
		t.Fatal("transport.Proxy 必须为 nil，否则控制请求可能被 HTTP_PROXY 转发出去")
	}
}

// TestBuildHTTPClientKeepsInjectedClient 断言注入的 client 不被改写。
//
// 压缩策略属于调用方：注入点只额外禁止重定向，其他 transport 配置（含 DisableCompression）
// 保持原样，避免调用方在自己的 transport 上做的取舍被悄悄覆盖。
func TestBuildHTTPClientKeepsInjectedClient(t *testing.T) {
	injectedTransport := &http.Transport{}
	injectedClient := &http.Client{Transport: injectedTransport}
	client := buildHTTPClient(injectedClient)
	if client.Transport != injectedTransport {
		t.Fatalf("transport = %v, want 注入的 transport 原样保留", client.Transport)
	}
	if injectedTransport.DisableCompression {
		t.Fatal("注入的 transport 不应被改写 DisableCompression")
	}
	if client.CheckRedirect == nil {
		t.Fatal("注入的 client 也必须禁止重定向")
	}
}

// TestGetDataRequestOmitsAcceptEncoding 断言生产构造的客户端发出的请求不带 gzip 协商。
//
// 走真实 HTTP 往返（Go 的 transport 只在允许压缩时才补 Accept-Encoding: gzip），因此能在
// 宿主机上证明线上行为，而不只是配置字段；沙箱禁止绑定 loopback 时按约定 skip。
func TestGetDataRequestOmitsAcceptEncoding(t *testing.T) {
	var observed string
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		observed = r.Header.Get("Accept-Encoding")
		_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
	})
	client := mustClient(t, server.URL, Options{})
	if _, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil)); err != nil {
		t.Fatalf("do: %v", err)
	}
	if observed != "" {
		t.Fatalf("Accept-Encoding = %q, want 空（不向 Whistle 请求 gzip）", observed)
	}
}
