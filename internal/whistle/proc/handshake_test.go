package proc

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
)

// handshakeServer 是可配置的 Whistle control API 模拟器。
type handshakeServer struct {
	mu sync.Mutex

	serverVersion string
	statusVersion string
	storage       string
	identity      *string
	caps          map[string]any
	pluginList    []map[string]any
	disabled      map[string]any
	multiEnv      any
	baseline      string
	selected      bool
	repairCaps    map[string]any
	ignoreAdd     bool
	// backRulesFirst 模拟 Whistle 反转 list 优先级的设置（ADR 0017 R21 视为 capability drift）。
	backRulesFirst bool

	methodLog  []string
	repairLog  []string
	milestone  bool
	postsEarly []string
}

// newHandshakeServer 构造默认全部匹配的模拟器。
func newHandshakeServer() *handshakeServer {
	return &handshakeServer{
		serverVersion: "2.10.9",
		statusVersion: "2.10.9",
		caps: map[string]any{
			"interceptHttpsConnects": true,
			"allowMultipleChoice":    true,
			"disabledAllRules":       false,
			"disabledAllPlugins":     false,
		},
		pluginList: []map[string]any{},
		disabled:   map[string]any{},
	}
}

// handler 返回模拟器 handler；p 在首次请求前由调用方赋值。
func (s *handshakeServer) handler(t *testing.T, p *plan.Plan) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.methodLog = append(s.methodLog, request.Method+" "+request.URL.Path)
		if request.Method != http.MethodGet && !s.milestone {
			s.postsEarly = append(s.postsEarly, request.Method+" "+request.URL.Path)
		}
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/cgi-bin/server-info":
			writeTestJSON(t, response, map[string]any{
				"ec": 0,
				"server": map[string]any{
					"pid": 4242, "port": p.Port, "version": s.serverVersion, "bip": "0.0.0.0",
				},
			})
		case "/cgi-bin/status":
			storage := s.storage
			if storage == "" {
				storage = p.EncodedStorage
			}
			if storage == p.EncodedStorage {
				s.milestone = true
			}
			writeTestJSON(t, response, map[string]any{
				"storage": storage, "version": s.statusVersion, "name": "whistle",
			})
		case "/cgi-bin/values/value":
			if s.identity == nil {
				writeTestJSON(t, response, map[string]any{"value": nil})
				return
			}
			writeTestJSON(t, response, map[string]any{"value": *s.identity})
		case "/cgi-bin/get-data":
			writeTestJSON(t, response, s.capabilitiesPayload(*p))
		case "/cgi-bin/intercept-https-connects":
			s.repairLog = append(s.repairLog, "https")
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/rules/allow-multiple-choice":
			s.repairLog = append(s.repairLog, "multiple")
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/rules/disable-all-rules":
			s.repairLog = append(s.repairLog, "rules")
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/plugins/disable-all-plugins":
			s.repairLog = append(s.repairLog, "plugins")
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/plugins/disable-plugin":
			s.repairLog = append(s.repairLog, "plugin")
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/rules/list2":
			payload := map[string]any{"": []string{"Default"}, "Default": ""}
			if s.baseline != "" {
				payload[""] = []string{"Default", control.ManagedSessionListName}
				payload[control.ManagedSessionListName] = s.baseline
			}
			writeTestJSON(t, response, payload)
		case "/cgi-bin/rules/list":
			entries := []any{}
			if s.baseline != "" {
				entries = append(entries, map[string]any{
					"name": control.ManagedSessionListName, "data": s.baseline, "selected": s.selected,
				})
			}
			payload := map[string]any{"ec": 0, "list": entries, "backRulesFirst": s.backRulesFirst}
			writeTestJSON(t, response, payload)
		case "/cgi-bin/rules/add":
			_ = request.ParseForm()
			if !s.ignoreAdd {
				s.baseline = request.PostForm.Get("value")
			}
			writeTestJSON(t, response, map[string]any{"ec": 0})
		case "/cgi-bin/rules/select":
			s.selected = true
			writeTestJSON(t, response, map[string]any{"ec": 0, "list": []string{control.ManagedSessionListName}})
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

// capabilitiesPayload 生成 get-data 响应。
func (s *handshakeServer) capabilitiesPayload(p plan.Plan) map[string]any {
	caps := map[string]any{
		"ec":                     0,
		"server":                 map[string]any{},
		"disabledPlugins":        s.disabled,
		"plugins":                map[string]any{},
		"interceptHttpsConnects": true,
		"allowMultipleChoice":    true,
		"disabledAllRules":       false,
		"disabledAllPlugins":     false,
	}
	for key, value := range s.caps {
		caps[key] = value
	}
	plugins := map[string]any{}
	for _, entry := range s.pluginList {
		protocol, _ := entry["protocol"].(string)
		plugins[protocol+":"] = map[string]any{
			"moduleName": entry["moduleName"],
			"version":    entry["version"],
			"path":       entry["path"],
		}
	}
	caps["plugins"] = plugins
	if s.multiEnv != nil {
		caps["server"] = map[string]any{"multiEnv": s.multiEnv}
	}
	return caps
}

// handshakeEnv 构造端口已固定的计划与 client。
//
// handler 在首次请求前拿到已赋值的 plan 指针；mutate 可为 nil，用来构造 allowlist/disabled
// 等不同 plugin 模式的计划。
func handshakeEnv(
	t *testing.T,
	mutate func(*plan.Options),
	factory func(*plan.Plan) http.HandlerFunc,
) (plan.Plan, *control.Client) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var p plan.Plan
	server := httptest.NewUnstartedServer(factory(&p))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	port := listener.Addr().(*net.TCPAddr).Port
	p = newUnitPlan(t, port, mutate)
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	return p, client
}

// itoaForTest 把端口转成 JSON 十进制文本。
func itoaForTest(value int) string { return strconv.Itoa(value) }

// identityPointer 返回 identity 值指针。
func identityPointer(value string) *string { return &value }

// newHandshakeAdapter 构造快速轮询的适配器。
func newHandshakeAdapter() *Adapter {
	return New(Options{
		Identity: newFakeIdentity(),
		Topology: fakeTopology{},
		Runner:   &fakeRunner{},
		Sleep: func(context.Context, time.Duration) bool {
			time.Sleep(time.Millisecond)
			return true
		},
	})
}

func TestHandshakeSuccessAndNoWritesBeforeMilestone(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.Ready || !result.PortOwned || result.Failure != nil {
		t.Fatalf("result = %+v", result)
	}
	if len(server.postsEarly) != 0 {
		t.Fatalf("writes before milestone: %v", server.postsEarly)
	}
	if result.Observation.Server.PID != 4242 || result.Observation.Status.Storage != p.EncodedStorage {
		t.Fatalf("observation = %+v", result.Observation)
	}
	if result.Observation.ManagedLists.BackRulesFirst {
		t.Fatalf("managed lists = %+v", result.Observation.ManagedLists)
	}
	if len(result.Observation.Repaired) != 0 {
		t.Fatalf("repaired = %+v", result.Observation.Repaired)
	}
	// 握手只做 capability 检查：managed list 的写入属于 materializer，握手阶段不允许出现任何 POST。
	// 检查点 1 的握手每次都会把 Session list 写回只含基线的正文，从而清掉已物化的 Session 规则。
	log := strings.Join(server.methodLog, ",")
	if strings.Contains(log, "POST ") {
		t.Fatalf("handshake wrote managed lists: %s", log)
	}
}

func TestHandshakePortOccupiedOnNonWhistleListener(t *testing.T) {
	p, client := handshakeEnv(t, nil, func(*plan.Plan) http.HandlerFunc {
		return func(response http.ResponseWriter, _ *http.Request) {
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write([]byte(`{"hello":"world"}`))
		}
	})
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.Ready || result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakePortOccupied {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakePortOccupiedOnStorageMismatch(t *testing.T) {
	server := newHandshakeServer()
	server.storage = "someone-else"
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakePortOccupied {
		t.Fatalf("result = %+v", result)
	}
	if len(server.postsEarly) != 0 {
		t.Fatalf("writes before proof: %v", server.postsEarly)
	}
}

func TestHandshakeStatusMalformedIsCollision(t *testing.T) {
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc {
		return func(response http.ResponseWriter, request *http.Request) {
			response.Header().Set("Content-Type", "application/json")
			switch request.URL.Path {
			case "/cgi-bin/server-info":
				_, _ = response.Write([]byte(`{"ec":0,"server":{"pid":4242,"port":` + itoaForTest(p.Port) + `,"version":"2.10.9","bip":"0.0.0.0"}}`))
			default:
				_, _ = response.Write([]byte(`[]`))
			}
		}
	})
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakePortOccupied {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeBindHostMismatchAfterMilestone(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc {
		base := server.handler(t, p)
		return func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/server-info" {
				response.Header().Set("Content-Type", "application/json")
				_, _ = response.Write([]byte(`{"ec":0,"server":{"pid":4242,"port":` + strconv.Itoa(p.Port) + `,"version":"2.10.9","bip":"127.0.0.1"}}`))
				return
			}
			base(response, request)
		}
	})
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Reason != "BIND_HOST_MISMATCH" {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeMalformedCapabilitiesAfterMilestone(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc {
		base := server.handler(t, p)
		return func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/get-data" {
				response.Header().Set("Content-Type", "application/json")
				_, _ = response.Write([]byte(`[]`))
				return
			}
			base(response, request)
		}
	})
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeAPIIncompatible {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeIdentityMismatch(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer("other-nonce")
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeIdentityMismatch {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeVersionUnsupported(t *testing.T) {
	server := newHandshakeServer()
	server.serverVersion = "2.10.5"
	server.statusVersion = "2.10.5"
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeVersionUnsupported {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeRepairsCapabilitiesOnce(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.caps = map[string]any{
		"interceptHttpsConnects": false,
		"allowMultipleChoice":    false,
		"disabledAllRules":       true,
		"disabledAllPlugins":     true,
	}
	server.repairCaps = map[string]any{
		"interceptHttpsConnects": true,
		"allowMultipleChoice":    true,
		"disabledAllRules":       false,
		"disabledAllPlugins":     false,
	}
	reads := 0
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc {
		base := server.handler(t, p)
		return func(response http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/cgi-bin/get-data" {
				reads++
				if reads > 1 {
					server.mu.Lock()
					server.caps = server.repairCaps
					server.mu.Unlock()
				}
			}
			base(response, request)
		}
	})
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.Ready || result.Failure != nil {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Observation.Repaired) != 4 {
		t.Fatalf("repaired = %+v", result.Observation.Repaired)
	}
	if !reflect.DeepEqual(server.repairLog, []string{"https", "multiple", "rules", "plugins"}) {
		t.Fatalf("repair log = %v", server.repairLog)
	}
}

func TestHandshakeCapabilityUnavailableAfterRepair(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.caps = map[string]any{"disabledAllRules": true}
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeCapabilityUnavailable {
		t.Fatalf("result = %+v", result)
	}
	if len(server.repairLog) != 1 || server.repairLog[0] != "rules" {
		t.Fatalf("repair log = %v", server.repairLog)
	}
}

func TestHandshakeMultiEnvFails(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.multiEnv = true
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Reason != "MULTI_ENV_ENABLED" {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeAllowlistPluginMissing(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, func(options *plan.Options) {
		options.Plugins = plan.PluginInput{AllowGlobal: true, Names: []string{"script"}}
	}, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakePluginUnavailable ||
		result.Failure.Reason != "PLUGIN_NOT_DISCOVERED" {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeAllowlistPluginPackageMismatch(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.pluginList = []map[string]any{
		{"protocol": "script", "moduleName": "whistle.other", "version": "1.0.0", "path": "/plugins/other"},
	}
	p, client := handshakeEnv(t, func(options *plan.Options) {
		options.Plugins = plan.PluginInput{AllowGlobal: true, Names: []string{"whistle.script"}}
	}, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.Failure == nil || result.Failure.Reason != "PLUGIN_PACKAGE_MISMATCH" {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeDisabledModeRejectsGlobalPlugins(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.pluginList = []map[string]any{
		{"protocol": "script", "moduleName": "whistle.script", "version": "1.0.0", "path": "/plugins/script"},
	}
	p, client := handshakeEnv(t, func(options *plan.Options) {
		options.Plugins = plan.PluginInput{AllowGlobal: false}
		options.DisabledPluginSentinel = "w2xsentinel"
	}, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.Failure == nil || result.Failure.Reason != "GLOBAL_PLUGIN_DISCOVERED" {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeRejectsBackRulesFirst(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	server.backRulesFirst = true
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	result := newHandshakeAdapter().Handshake(context.Background(), p, client)
	if result.Failure == nil || result.Failure.Reason != "BACK_RULES_FIRST_ENABLED" ||
		result.Failure.Kind != HandshakeCapabilityUnavailable {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeTimeoutBeforeMilestone(t *testing.T) {
	p, client := handshakeEnv(t, nil, func(*plan.Plan) http.HandlerFunc {
		return func(response http.ResponseWriter, _ *http.Request) {
			response.WriteHeader(http.StatusInternalServerError)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result := newHandshakeAdapter().Handshake(ctx, p, client)
	if result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeTimeout {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeTimeoutAfterMilestoneWhenNonceMissing(t *testing.T) {
	server := newHandshakeServer()
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result := newHandshakeAdapter().Handshake(ctx, p, client)
	if !result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakeTimeout {
		t.Fatalf("result = %+v", result)
	}
}

func TestHandshakeCancelled(t *testing.T) {
	server := newHandshakeServer()
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := newHandshakeAdapter().Handshake(ctx, p, client)
	if result.Failure == nil || result.Failure.Kind != HandshakeCancelled {
		t.Fatalf("result = %+v", result)
	}
}

// TestAwaitPortOwnershipThenPreflightMatchesHandshake 证明拆分后的两段组合与 Handshake 等价。
//
// session new 需要先记录 spawn-observed checkpoint 再做 preflight 写请求，因此必须能单独调用
// AwaitPortOwnership；这里断言拆分没有改变 milestone 判定与最终证据。
func TestAwaitPortOwnershipThenPreflightMatchesHandshake(t *testing.T) {
	server := newHandshakeServer()
	server.identity = identityPointer(testNonce)
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc { return server.handler(t, p) })
	adapter := newHandshakeAdapter()
	owned, failure := adapter.AwaitPortOwnership(context.Background(), p, client)
	if failure != nil {
		t.Fatalf("ownership failure = %+v", failure)
	}
	if owned.Status.Storage != p.EncodedStorage || owned.Server.Port != p.Port {
		t.Fatalf("ownership = %+v", owned)
	}
	if len(server.postsEarly) != 0 {
		t.Fatalf("writes before milestone: %v", server.postsEarly)
	}
	observation, failure := adapter.Preflight(context.Background(), p, client, owned)
	if failure != nil {
		t.Fatalf("preflight failure = %+v", failure)
	}
	if observation.Server.PID != owned.Server.PID || observation.ManagedLists.BackRulesFirst {
		t.Fatalf("observation = %+v", observation)
	}

	// 同一份计划上用组合入口再跑一次，结果形状必须一致。
	direct := adapter.Handshake(context.Background(), p, client)
	if !direct.Ready || !direct.PortOwned || direct.Stage != HandshakeStageManagedLists {
		t.Fatalf("handshake = %+v", direct)
	}
	if direct.Observation.Server != observation.Server || direct.Observation.Status != observation.Status {
		t.Fatalf("composed observation = %+v, direct = %+v", observation, direct.Observation)
	}
}

// TestPreflightRejectsStorageMismatch 证明单独调用 Preflight 也不会接受其它实例的证据。
func TestPreflightRejectsStorageMismatch(t *testing.T) {
	p, client := handshakeEnv(t, nil, func(p *plan.Plan) http.HandlerFunc {
		return newHandshakeServer().handler(t, p)
	})
	owned := OwnershipProbe{
		Server: control.ServerInfo{Port: p.Port, Version: p.Installation.Version, BindHost: plan.BindHost, PID: 4242},
		Status: control.Status{Version: p.Installation.Version, Storage: "someone-else"},
	}
	_, failure := newHandshakeAdapter().Preflight(context.Background(), p, client, owned)
	if failure == nil || failure.Kind != HandshakePortOccupied || failure.Stage != HandshakeStageSpawn {
		t.Fatalf("failure = %+v", failure)
	}
}

// writeTestJSON 在测试里序列化任意 payload。
func writeTestJSON(t *testing.T, response http.ResponseWriter, payload any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	response.Header().Set("Content-Type", "application/json")
	_, _ = response.Write(encoded)
}
