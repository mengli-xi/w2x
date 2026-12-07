package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// newTestClient 在 127.0.0.1 的随机端口上启动 handler，并返回指向它的客户端。
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", listener.Addr())
	}
	client, err := New(address.Port)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client
}

// writeJSON 写入固定 JSON 响应。
func writeJSON(t *testing.T, response http.ResponseWriter, body string) {
	t.Helper()
	response.Header().Set("Content-Type", "application/json")
	_, _ = response.Write([]byte(body))
}

func TestServerInfoSuccess(t *testing.T) {
	var observedPath string
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		observedPath = request.URL.Path
		writeJSON(t, response, `{"ec":0,"server":{"pid":4242,"port":18899,"version":"2.10.9","bip":"0.0.0.0"}}`)
	})
	info, failure := client.ServerInfo(context.Background())
	if failure != nil {
		t.Fatalf("ServerInfo: %v", failure)
	}
	if observedPath != "/cgi-bin/server-info" {
		t.Fatalf("path = %q", observedPath)
	}
	if info.PID != 4242 || info.Port != 18899 || info.Version != "2.10.9" || info.BindHost != "0.0.0.0" {
		t.Fatalf("info = %+v", info)
	}
}

func TestServerInfoRejectsInvalidShapes(t *testing.T) {
	cases := map[string]string{
		"non-object":     `[]`,
		"invalid json":   `{`,
		"ec":             `{"ec":1,"server":{"pid":1,"port":1,"version":"2.10.9","bip":"0.0.0.0"}}`,
		"missing server": `{"ec":0}`,
		"string pid":     `{"ec":0,"server":{"pid":"1","port":1,"version":"2.10.9","bip":"0.0.0.0"}}`,
		"zero port":      `{"ec":0,"server":{"pid":1,"port":0,"version":"2.10.9","bip":"0.0.0.0"}}`,
		"empty version":  `{"ec":0,"server":{"pid":1,"port":1,"version":"","bip":"0.0.0.0"}}`,
		"missing bip":    `{"ec":0,"server":{"pid":1,"port":1,"version":"2.10.9"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
				writeJSON(t, response, body)
			})
			if _, failure := client.ServerInfo(context.Background()); failure == nil || failure.Kind != FailureIncompatible {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}

func TestStatusRequiresWhistleName(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{"storage":"encoded","version":"2.10.9","name":"whistle"}`)
	})
	status, failure := client.Status(context.Background())
	if failure != nil || status.Storage != "encoded" || status.Version != "2.10.9" {
		t.Fatalf("status = %+v failure=%v", status, failure)
	}
	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{"storage":"encoded","version":"2.10.9","name":"other"}`)
	})
	if _, failure := client.Status(context.Background()); failure == nil || failure.Reason != "STATUS_SHAPE_INVALID" {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestIdentityValue(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("key") != "w2x.identity" {
			t.Errorf("key = %q", request.URL.Query().Get("key"))
		}
		writeJSON(t, response, `{"value":"abc"}`)
	})
	value, present, failure := client.IdentityValue(context.Background(), "w2x.identity")
	if failure != nil || !present || value != "abc" {
		t.Fatalf("value=%q present=%t failure=%v", value, present, failure)
	}

	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{"value":null}`)
	})
	_, present, failure = client.IdentityValue(context.Background(), "w2x.identity")
	if failure != nil || present {
		t.Fatalf("null value: present=%t failure=%v", present, failure)
	}
	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{"value":42}`)
	})
	if _, _, failure := client.IdentityValue(context.Background(), "w2x.identity"); failure == nil || failure.Kind != FailureIncompatible {
		t.Fatalf("non-string failure = %v", failure)
	}
}

func TestCapabilitiesFullShape(t *testing.T) {
	var query string
	client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
		query = request.URL.RawQuery
		writeJSON(t, response, `{
			"ec":0,
			"server":{"pid":4242,"multiEnv":false},
			"interceptHttpsConnects":true,
			"allowMultipleChoice":true,
			"disabledAllRules":false,
			"disabledAllPlugins":false,
			"disabledPlugins":{"alpha":1,"beta":false},
			"plugins":{
				"zeta:":{"moduleName":"whistle.zeta","version":"2.0.0","path":"/plugins/zeta"},
				"alpha:":{"moduleName":"whistle.alpha","version":"1.0.0","path":"/plugins/alpha"},
				"invalid:":{"moduleName":"","version":"1.0.0","path":"/plugins/invalid"},
				"not-a-plugin":{"moduleName":"x","version":"1","path":"/p"}
			},
			"additive":true
		}`)
	})
	caps, failure := client.Capabilities(context.Background())
	if failure != nil {
		t.Fatalf("Capabilities: %v", failure)
	}
	if !strings.Contains(query, "startTime=-1") || !strings.Contains(query, "startSvrLogTime=-3") || !strings.Contains(query, "count=1") {
		t.Fatalf("query = %q", query)
	}
	if !caps.InterceptHttpsConnects || !caps.AllowMultipleChoice || caps.DisabledAllRules || caps.DisabledAllPlugins {
		t.Fatalf("capabilities = %+v", caps)
	}
	if !caps.DisabledPlugins["alpha"] || caps.DisabledPlugins["beta"] {
		t.Fatalf("disabledPlugins = %#v", caps.DisabledPlugins)
	}
	if caps.MultiEnv == nil || *caps.MultiEnv {
		t.Fatalf("multiEnv = %v", caps.MultiEnv)
	}
	if len(caps.Plugins) != 2 || caps.Plugins[0].Protocol != "alpha" || caps.Plugins[1].Protocol != "zeta" {
		t.Fatalf("plugins = %+v", caps.Plugins)
	}
	if caps.Plugins[0] != (PluginEntry{Protocol: "alpha", ModuleName: "whistle.alpha", Version: "1.0.0", Path: "/plugins/alpha"}) {
		t.Fatalf("entry = %+v", caps.Plugins[0])
	}
}

func TestCapabilitiesMultiEnv(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{
			"ec":0,
			"server":{},
			"interceptHttpsConnects":true,
			"allowMultipleChoice":true,
			"disabledAllRules":false,
			"disabledAllPlugins":false,
			"disabledPlugins":{},
			"plugins":{}
		}`)
	})
	caps, failure := client.Capabilities(context.Background())
	if failure != nil || caps.MultiEnv != nil {
		t.Fatalf("caps=%+v failure=%v", caps, failure)
	}

	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{
			"ec":0,
			"server":{"multiEnv":true},
			"interceptHttpsConnects":true,
			"allowMultipleChoice":true,
			"disabledAllRules":false,
			"disabledAllPlugins":false,
			"disabledPlugins":{},
			"plugins":{}
		}`)
	})
	caps, failure = client.Capabilities(context.Background())
	if failure != nil || caps.MultiEnv == nil || !*caps.MultiEnv {
		t.Fatalf("caps=%+v failure=%v", caps, failure)
	}

	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{
			"ec":0,
			"server":{"multiEnv":"true"},
			"interceptHttpsConnects":true,
			"allowMultipleChoice":true,
			"disabledAllRules":false,
			"disabledAllPlugins":false,
			"disabledPlugins":{},
			"plugins":{}
		}`)
	})
	if _, failure := client.Capabilities(context.Background()); failure == nil || failure.Reason != "GET_DATA_MULTI_ENV_INVALID" {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestCapabilitiesRejectsMissingAndInvalidFields(t *testing.T) {
	base := map[string]string{
		"ec":                     `0`,
		"server":                 `{}`,
		"interceptHttpsConnects": `true`,
		"allowMultipleChoice":    `true`,
		"disabledAllRules":       `false`,
		"disabledAllPlugins":     `false`,
		"disabledPlugins":        `{}`,
		"plugins":                `{}`,
	}
	build := func(mutate func(map[string]string)) string {
		copy := make(map[string]string, len(base))
		for key, value := range base {
			copy[key] = value
		}
		mutate(copy)
		parts := make([]string, 0, len(copy))
		for key, value := range copy {
			parts = append(parts, fmt.Sprintf("%q:%s", key, value))
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	cases := map[string]string{
		"missing intercept": build(func(fields map[string]string) { delete(fields, "interceptHttpsConnects") }),
		"string boolean":    build(func(fields map[string]string) { fields["allowMultipleChoice"] = `"true"` }),
		"missing disabled":  build(func(fields map[string]string) { delete(fields, "disabledPlugins") }),
		"bad plugin key":    build(func(fields map[string]string) { fields["disabledPlugins"] = `{"Bad":1}` }),
		"bad plugin value":  build(func(fields map[string]string) { fields["disabledPlugins"] = `{"alpha":{}}` }),
		"plugins array":     build(func(fields map[string]string) { fields["plugins"] = `[]` }),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
				writeJSON(t, response, body)
			})
			if _, failure := client.Capabilities(context.Background()); failure == nil || failure.Kind != FailureIncompatible {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}

func TestRepairCapabilityRequests(t *testing.T) {
	cases := []struct {
		repair   Repair
		path     string
		expected url.Values
	}{
		{Repair{Kind: RepairHTTPSIntercept}, "/cgi-bin/intercept-https-connects", url.Values{"interceptHttpsConnects": {"1"}}},
		{Repair{Kind: RepairMultipleChoice}, "/cgi-bin/rules/allow-multiple-choice", url.Values{"allowMultipleChoice": {"1"}}},
		{Repair{Kind: RepairRules}, "/cgi-bin/rules/disable-all-rules", url.Values{"disabledAllRules": {"0"}}},
		{Repair{Kind: RepairGlobalPlugins}, "/cgi-bin/plugins/disable-all-plugins", url.Values{"disabledAllPlugins": {"0"}}},
		{Repair{Kind: RepairEnabledPlugin, Protocol: "alpha"}, "/cgi-bin/plugins/disable-plugin", url.Values{"name": {"alpha"}, "disabled": {"0"}}},
	}
	for _, testCase := range cases {
		var observedPath string
		var observedForm url.Values
		client := newTestClient(t, func(response http.ResponseWriter, request *http.Request) {
			observedPath = request.URL.Path
			if err := request.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			observedForm = request.PostForm
			writeJSON(t, response, `{"ec":0}`)
		})
		if failure := client.RepairCapability(context.Background(), testCase.repair); failure != nil {
			t.Fatalf("%v: %v", testCase.repair, failure)
		}
		if observedPath != testCase.path || observedForm.Encode() != testCase.expected.Encode() {
			t.Fatalf("%v: path=%q form=%q", testCase.repair, observedPath, observedForm.Encode())
		}
	}

	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		writeJSON(t, response, `{"ec":1}`)
	})
	if failure := client.RepairCapability(context.Background(), Repair{Kind: RepairRules}); failure == nil || failure.Reason != "MUTATION_ACK_INVALID" {
		t.Fatalf("ack failure = %+v", failure)
	}
	invalid := newTestClient(t, func(http.ResponseWriter, *http.Request) {})
	if failure := invalid.RepairCapability(context.Background(), Repair{Kind: "unknown"}); failure == nil {
		t.Fatal("unknown repair must fail without a request")
	}
}

func TestEnsureManagedListWritesAndReadsBack(t *testing.T) {
	state := &rulesState{value: "old", selected: false}
	client := newTestClient(t, state.handler(t))
	snapshot, failure := client.ReadManagedList(context.Background(), ManagedSessionListName)
	if failure != nil {
		t.Fatalf("ReadManagedList: %v", failure)
	}
	if !snapshot.Present || snapshot.Value != "old" || snapshot.Selected {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	snapshot, failure = client.EnsureManagedList(context.Background(), ManagedSessionListName, HTTPSInterceptBaseline)
	if failure != nil {
		t.Fatalf("EnsureManagedList: %v", failure)
	}
	if !snapshot.Present || snapshot.Value != HTTPSInterceptBaseline || !snapshot.Selected {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if state.addCalls != 1 || state.selectCalls != 1 {
		t.Fatalf("add=%d select=%d", state.addCalls, state.selectCalls)
	}

	// 已经匹配时不产生写请求。
	if _, failure := client.EnsureManagedList(context.Background(), ManagedSessionListName, HTTPSInterceptBaseline); failure != nil {
		t.Fatalf("second EnsureManagedList: %v", failure)
	}
	if state.addCalls != 1 || state.selectCalls != 1 {
		t.Fatalf("idempotent add=%d select=%d", state.addCalls, state.selectCalls)
	}
}

func TestManagedListMalformedResponses(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"list2 names": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default","w2x-session-managed"]}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[]}`)
		},
		"list selected": func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/rules/list2" {
				writeJSON(t, response, `{"":["Default"],"Default":""}`)
				return
			}
			writeJSON(t, response, `{"ec":0,"list":[{"name":"w2x-session-managed","data":"","selected":"yes"}]}`)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, handler)
			if _, failure := client.ReadManagedList(context.Background(), ManagedSessionListName); failure == nil || failure.Kind != FailureIncompatible {
				t.Fatalf("failure = %+v", failure)
			}
		})
	}
}

func TestControlTimeoutAndUnreachable(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		writeJSON(t, response, `{}`)
	}).WithRequestTimeout(20 * time.Millisecond)
	if _, failure := client.ServerInfo(context.Background()); failure == nil || failure.Kind != FailureTimeout {
		t.Fatalf("timeout failure = %+v", failure)
	}

	// 取一个刚关闭的端口；连接应得到 unreachable 而不是成功或 timeout。
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	closedClient, err := New(port)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, failure := closedClient.ServerInfo(context.Background()); failure == nil || failure.Kind != FailureUnreachable {
		t.Fatalf("unreachable failure = %+v", failure)
	}
}

func TestControlHTTPErrorAndOversize(t *testing.T) {
	client := newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNotFound)
	})
	if _, failure := client.Status(context.Background()); failure == nil || failure.Kind != FailureHTTP || failure.StatusCode != 404 {
		t.Fatalf("http failure = %+v", failure)
	}

	client = newTestClient(t, func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte(strings.Repeat("a", MaxResponseBytes+10)))
	})
	if _, failure := client.ServerInfo(context.Background()); failure == nil || failure.Reason != "RESPONSE_TOO_LARGE" {
		t.Fatalf("oversize failure = %+v", failure)
	}
}

func TestNewRejectsInvalidPort(t *testing.T) {
	for _, port := range []int{0, -1, 70000} {
		if _, err := New(port); err == nil {
			t.Errorf("port %d must be rejected", port)
		}
	}
}

// rulesState 用一个最小状态机模拟 Whistle 的 named list API。
type rulesState struct {
	value       string
	selected    bool
	addCalls    int
	selectCalls int
}

func (s *rulesState) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(response http.ResponseWriter, request *http.Request) {
		s.handle(t, response, request)
	}
}

func (s *rulesState) handle(t *testing.T, response http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/cgi-bin/rules/list2":
		if s.value == "" {
			writeJSON(t, response, `{"":["Default"],"Default":""}`)
			return
		}
		payload := map[string]any{
			"":                     []string{"Default", ManagedSessionListName},
			"Default":              "",
			ManagedSessionListName: s.value,
		}
		writeTestJSON(t, response, payload)
	case "/cgi-bin/rules/list":
		entries := []any{}
		if s.value != "" {
			entries = append(entries, map[string]any{"name": ManagedSessionListName, "data": s.value, "selected": s.selected})
		}
		writeTestJSON(t, response, map[string]any{"ec": 0, "list": entries})
	case "/cgi-bin/rules/add":
		s.addCalls++
		_ = request.ParseForm()
		s.value = request.PostForm.Get("value")
		writeJSON(t, response, `{"ec":0}`)
	case "/cgi-bin/rules/select":
		s.selectCalls++
		s.selected = true
		writeJSON(t, response, `{"ec":0,"list":["`+ManagedSessionListName+`"]}`)
	default:
		response.WriteHeader(http.StatusNotFound)
	}
}

// writeTestJSON 序列化任意对象。
func writeTestJSON(t *testing.T, response http.ResponseWriter, payload any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	writeJSON(t, response, string(encoded))
}
