// 独立上游性能实验，不是产品实现。只保留已读 ID/真实长度，不缓存第二份正文。
// 用法：go run scripts/bench-cache-reconciliation.go -out docs/notes/benchmarks/cache-reconciliation.json
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// cached 只保留已读请求的身份和真实正文进度，不持有正文副本。
type cached struct{ ID, Status string }

// item 只解析实验校验所需字段；不作为产品流量模型。
type item struct {
	ID      string  `json:"id"`
	URL     string  `json:"url"`
	EndTime float64 `json:"endTime"`
	Req     struct {
		Base64 *string `json:"base64"`
	} `json:"req"`
	Res struct {
		Base64     *string `json:"base64"`
		Size       int     `json:"size"`
		StatusCode int     `json:"statusCode"`
	} `json:"res"`
}

// envelope 对应本实验使用的 Whistle get-data 响应，不保存历史快照。
type envelope struct {
	EC   int `json:"ec"`
	Data struct {
		NewIDs []string        `json:"newIds"`
		LastID string          `json:"lastId"`
		Data   map[string]item `json:"data"`
	} `json:"data"`
}

// series 汇总一条读取路径的成本与失败，扫描未完成不能记作成功。
type series struct {
	Requests  int       `json:"requests"`
	Bytes     int64     `json:"decoded_json_bytes"`
	Errors    int       `json:"errors"`
	Missing   int       `json:"missing_ids"`
	Invalid   int       `json:"invalid_items"`
	Durations []float64 `json:"durations_ms,omitempty"`
	Overruns  int       `json:"rounds_over_interval"`
	Skipped   int       `json:"skipped_scheduled_starts"`
	Completed int       `json:"completed_rounds"`
	Failure   string    `json:"first_failure,omitempty"`
}

// result 保存单个条件的实测指标，RSS/Heap 只能声称采样最大值。
type result struct {
	Condition         string  `json:"condition"`
	ScheduledSeconds  float64 `json:"scheduled_seconds"`
	WallSeconds       float64 `json:"measured_wall_seconds"`
	WhistleCPUSeconds float64 `json:"whistle_cpu_seconds"`
	GoCPUSeconds      float64 `json:"go_cpu_seconds"`
	WhistleCPUPercent float64 `json:"whistle_cpu_percent_one_core"`
	GoCPUPercent      float64 `json:"go_cpu_percent_one_core"`
	WhistleRSSMax     uint64  `json:"whistle_rss_sample_max_bytes"`
	GoRSSMax          uint64  `json:"go_rss_sample_max_bytes"`
	GoHeapMax         uint64  `json:"go_heap_alloc_sample_max_bytes"`
	Samples           int     `json:"memory_samples"`
	Foreground        series  `json:"foreground"`
	Background        series  `json:"background"`
	DetailP50         float64 `json:"detail_p50_ms"`
	DetailP95         float64 `json:"detail_p95_ms"`
	DetailMax         float64 `json:"detail_max_ms"`
}

// loadResult 关联负载验证、各对照条件及本次资源回收结果。
type loadResult struct {
	Count                int      `json:"requests"`
	BodyBytes            int      `json:"response_body_bytes_each"`
	Verified             int      `json:"verified_complete_cached_requests"`
	PostVerified         int      `json:"known_ids_present_after_all_conditions"`
	PreparationJSONBytes int64    `json:"preparation_decoded_json_bytes"`
	CollectorStopped     bool     `json:"no_collector_started"`
	Cleanup              bool     `json:"owned_child_exit_confirmed"`
	Results              []result `json:"conditions"`
	Error                string   `json:"error,omitempty"`
	PreservedDirectory   string   `json:"preserved_directory,omitempty"`
}

// report 是可复核的实验报告，不包含流量正文或用户 Session 状态。
type report struct {
	Started     string            `json:"started_utc"`
	Versions    map[string]string `json:"versions"`
	Parameters  map[string]any    `json:"parameters"`
	Limitations []string          `json:"limitations"`
	Loads       []loadResult      `json:"loads"`
}

// probe 共用无正文缓存的 HTTP 客户端与已验证 ID 清单。
type probe struct {
	client   *http.Client
	endpoint string
	size     int
	origin   string
	known    []cached
}

// 固定 identity 编码，关闭自动解压：计数为 HTTP 实体 JSON 字节，不含 HTTP framing/TCP overhead。
// 轻量路径依据 Whistle 2.10.9 getList/setBody 的已读长度协议，仅用于已验证完整的静态请求；
// 响应形状、字段或正文省略不符合预期时，本轮失败，不把少传数据伪装成性能收益。
func (p *probe) query(ids []cached, light bool, cursor string) (envelope, int64, error) {
	q := url.Values{"startTime": {cursor}, "count": {"100"}, "startSvrLogTime": {"-3"}, "startLogTime": {"-3"}}
	if len(ids) > 0 {
		names := make([]string, len(ids))
		statuses := make([]string, len(ids))
		for i, id := range ids {
			names[i] = id.ID
			statuses[i] = id.Status
		}
		q.Set("ids", strings.Join(names, ","))
		if light {
			q.Set("status", strings.Join(statuses, ","))
		}
	}
	req, err := http.NewRequest("GET", p.endpoint+"/cgi-bin/get-data?"+q.Encode(), nil)
	if err != nil {
		return envelope{}, 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := p.client.Do(req)
	if err != nil {
		// 保留传输原因，但不把含请求 ID 的完整 URL 写入聚合报告。
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return envelope{}, 0, fmt.Errorf("upstream request failed: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024*1024+1))
	if err != nil {
		return envelope{}, int64(len(b)), fmt.Errorf("upstream body read failed: %w", err)
	}
	if len(b) > 128*1024*1024 || resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "" {
		return envelope{}, int64(len(b)), fmt.Errorf("upstream response rejected: status=%d encoding=%q bytes=%d", resp.StatusCode, resp.Header.Get("Content-Encoding"), len(b))
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return e, int64(len(b)), fmt.Errorf("upstream JSON invalid: %w", err)
	}
	if e.EC != 0 || e.Data.Data == nil {
		return e, int64(len(b)), fmt.Errorf("upstream envelope invalid: ec=%d data_present=%t", e.EC, e.Data.Data != nil)
	}
	return e, int64(len(b)), nil
}
func (p *probe) valid(v item, id string, light bool) bool {
	if v.ID != id || v.EndTime <= 0 || v.Res.Size != p.size || v.Res.StatusCode != 200 {
		return false
	}
	if light {
		return v.Res.Base64 == nil && v.Req.Base64 == nil
	}
	if v.Res.Base64 == nil || !strings.HasPrefix(v.URL, p.origin+"/bench/") {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(*v.Res.Base64)
	return err == nil && len(b) == p.size && bytes.Count(b, []byte{'x'}) == p.size
}
func (p *probe) read(s *series, ids []cached, light bool) {
	e, n, err := p.query(ids, light, "-1")
	s.Requests++
	s.Bytes += n
	if err != nil {
		s.Errors++
		if s.Failure == "" {
			s.Failure = err.Error()
		}
		return
	}
	for _, id := range ids {
		v, ok := e.Data.Data[id.ID]
		if !ok {
			s.Missing++
			continue
		}
		if !p.valid(v, id.ID, light) {
			s.Invalid++
		}
	}
}

// 每轮逐批读，只有整轮完成才计数；不并发重叠扫描，超期和漏掉的起点单独报告。
func (p *probe) scan(s *series, light bool) {
	for start := 0; start < len(p.known); start += 100 {
		end := min(start+100, len(p.known))
		p.read(s, p.known[start:end], light)
	}
}
func checkSeries(s series) bool { return s.Errors == 0 && s.Missing == 0 && s.Invalid == 0 }

func main() {
	loads := flag.String("loads", "1000:8192,3000:65536", "count:response-bytes, separated by commas")
	seconds := flag.Int("seconds", 16, "scheduled seconds per condition")
	out := flag.String("out", "docs/notes/benchmarks/cache-reconciliation.json", "aggregate JSON output")
	flag.Parse()
	if *seconds < 1 {
		panic("seconds must be positive")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	r := report{Started: time.Now().UTC().Format(time.RFC3339), Versions: map[string]string{"go": runtime.Version(), "node": version("node", "--version"), "whistle": version("w2", "--version"), "os": runtime.GOOS + "/" + runtime.GOARCH}, Parameters: map[string]any{"launcher": "direct Node child via official Whistle module; no w2x/Collector; stdin capability exit + reaped child Wait; global plugins disabled", "seconds_per_condition": *seconds, "foreground_hz": 4, "scan_batch_items": 100, "req_cache_size": 10000, "compression": "Accept-Encoding: identity; automatic decompression disabled; bytes count JSON entity, excludes HTTP framing", "memory_sample_interval_ms": 250, "background_first_scan": "immediate, then anchored interval; non-overlapping; missed starts counted", "cpu": "cumulative CPU delta / measured wall; one core = 100%; ps helper CPU excluded", "order": "baseline, known-ID light 5s, known-ID light 1s, full-body 5s, baseline repeat", "full_body_validation": "every full response base64 decoded; exact synthetic length and all bytes x checked", "light_validation": "known ID/endTime/res.size/status retained; request and response base64 absent; offsets from verified complete reads"}, Limitations: []string{"Synthetic static completed requests only; not an end-to-end Go product benchmark.", "Known-ID reconciliation cannot discover never-observed requests or count unobserved evictions.", "No second traffic/body cache; only known IDs and actual observed base64 lengths retained.", "Foreground and background share one Go process; Go CPU includes JSON parsing/body verification and sampler, excludes CLI setup and ps subprocess CPU.", "RSS/Go heap are sampled maxima, not guaranteed true peaks; Whistle CPU uses ps cumulative time precision.", "Fixed condition order and repeated baseline expose but do not eliminate host noise or GC/order effects.", "Scans in progress finish before measurement closes; measured wall includes draining, and overdue/skipped scans are reported."}}
	failed := false
	for _, spec := range strings.Split(*loads, ",") {
		var count, size int
		if _, err := fmt.Sscanf(spec, "%d:%d", &count, &size); err != nil || count < 1 || count > 5000 || size < 1 || size > 128*1024 {
			panic("invalid load")
		}
		fmt.Printf("load %d x %d: preparing isolated owned session\n", count, size)
		lr := runLoad(ctx, count, size, time.Duration(*seconds)*time.Second)
		r.Loads = append(r.Loads, lr)
		if lr.Error != "" {
			failed = true
		}
		if ctx.Err() != nil {
			break
		}
	}
	must(os.MkdirAll(filepath.Dir(*out), 0700))
	b, err := json.MarshalIndent(r, "", "  ")
	must(err)
	must(os.WriteFile(*out, append(b, '\n'), 0600))
	fmt.Printf("aggregate results: %s\n", *out)
	if failed {
		os.Exit(1)
	}
}
func runLoad(ctx context.Context, count, size int, duration time.Duration) (lr loadResult) {
	lr.Count = count
	lr.BodyBytes = size
	temp, err := os.MkdirTemp("", "w2x-cache-bench-")
	if err != nil {
		lr.Error = fmt.Sprintf("mkdtemp failed: %v", err)
		return
	}
	home := filepath.Join(temp, "home")
	workspace := filepath.Join(temp, "workspace")
	must(os.MkdirAll(home, 0700))
	must(os.MkdirAll(workspace, 0700))
	env := []string{}
	for _, entry := range os.Environ() {
		k := strings.SplitN(entry, "=", 2)[0]
		if k != "HOME" && k != "WHISTLE_PATH" && k != "W2X_SESSION" && k != "W2X_FORMAT" {
			env = append(env, entry)
		}
	}
	env = append(env, "HOME="+home, "WHISTLE_PATH="+filepath.Join(temp, "whistle"), "W2X_FORMAT=json")
	// 只启动本脚本的直接子进程，不创建 w2x Session/Collector，也不接管任何既有 PID。
	child, endpoint, err := startOwnedWhistle(ctx, workspace, env)
	defer func() {
		var killErr error
		if child != nil {
			killErr = child.close()
		}
		if killErr == nil {
			lr.Cleanup = true
			if err := os.RemoveAll(temp); err != nil {
				lr.Error = "temporary directory removal failed"
				lr.PreservedDirectory = temp
			}
		} else {
			lr.Error = joinError(lr.Error, "owned child exit unproven")
			lr.PreservedDirectory = temp
		}
		if lr.Error != "" {
			fmt.Printf("load failed: %s; cleanup confirmed=%t", lr.Error, lr.Cleanup)
			if lr.PreservedDirectory != "" {
				fmt.Printf("; preserved=%s", lr.PreservedDirectory)
			}
			fmt.Println()
		}
	}()
	if err != nil {
		lr.Error = fmt.Sprintf("direct Whistle startup failed: %v", err)
		return
	}
	lr.CollectorStopped = true
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() != "127.0.0.1" {
		lr.Error = "control endpoint not loopback"
		return
	}
	payload := bytes.Repeat([]byte{'x'}, size)
	fixture := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bench/") {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Write(payload)
	})}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		lr.Error = fmt.Sprintf("fixture listen failed: %v", err)
		return
	}
	go fixture.Serve(listener)
	defer fixture.Close()
	origin := "http://" + listener.Addr().String()
	proxyTransport := &http.Transport{Proxy: http.ProxyURL(u), DisableCompression: true, MaxIdleConnsPerHost: 16}
	traffic := &http.Client{Transport: proxyTransport, Timeout: 30 * time.Second}
	defer proxyTransport.CloseIdleConnections()
	jobs := make(chan int)
	var wg sync.WaitGroup
	var populateError error
	var mu sync.Mutex
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/bench/%d", origin, i), nil)
				if err == nil {
					var resp *http.Response
					resp, err = traffic.Do(req)
					if err == nil {
						var b []byte
						b, err = io.ReadAll(resp.Body)
						resp.Body.Close()
						if err == nil && (resp.StatusCode != 200 || !bytes.Equal(b, payload)) {
							err = errors.New("fixture response mismatch")
						}
					}
				}
				if err != nil {
					mu.Lock()
					if populateError == nil {
						populateError = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for i := 0; i < count; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if populateError != nil {
		lr.Error = fmt.Sprintf("fixture population failed: %v", populateError)
		return
	}
	tr := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4}
	defer tr.CloseIdleConnections()
	p := probe{client: &http.Client{Transport: tr, Timeout: 30 * time.Second}, endpoint: endpoint, size: size, origin: origin}
	// 有界 readiness 验证而非 sleep：分页并确认每个合成 URL 的缓存正文完整，再保留实际长度。
	deadline := time.Now().Add(45 * time.Second)
	verified := map[string]cached{}
	cursor := "0"
	for len(verified) < count && time.Now().Before(deadline) && ctx.Err() == nil {
		e, n, err := p.query(nil, false, cursor)
		lr.PreparationJSONBytes += n
		if err != nil {
			lr.Error = fmt.Sprintf("cache discovery failed: %v", err)
			return
		}
		for _, id := range e.Data.NewIDs {
			v, ok := e.Data.Data[id]
			if !ok {
				continue
			}
			if !p.valid(v, id, false) {
				continue
			}
			tail := strings.TrimPrefix(v.URL, origin+"/bench/")
			index, err := strconv.Atoi(tail)
			if err != nil || index < 0 || index >= count {
				continue
			}
			verified[tail] = cached{ID: id, Status: "-" + strconv.Itoa(len(*v.Res.Base64))}
		}
		if e.Data.LastID != "" {
			cursor = e.Data.LastID
		} else {
			cursor = "0"
		}
		if len(e.Data.NewIDs) == 0 {
			runtime.Gosched()
		}
	}
	if len(verified) != count {
		lr.Error = "cache readiness incomplete"
		return
	}
	for i := 0; i < count; i++ {
		p.known = append(p.known, verified[strconv.Itoa(i)])
	}
	lr.Verified = len(verified)
	// 所有已知 ID 预检轻量协议，确保未以虚构 offset 压低流量。
	var pre series
	p.scan(&pre, true)
	lr.PreparationJSONBytes += pre.Bytes
	if !checkSeries(pre) {
		lr.Error = "light protocol preflight failed"
		return
	}
	modes := []struct {
		name     string
		interval time.Duration
		light    bool
	}{{"baseline", 0, false}, {"known_id_light_5s", 5 * time.Second, true}, {"known_id_light_1s", time.Second, true}, {"full_body_5s", 5 * time.Second, false}, {"baseline_repeat", 0, false}}
	for _, mode := range modes {
		if ctx.Err() != nil {
			lr.Error = "interrupted"
			return
		}
		fmt.Printf("load %d x %d: %s\n", count, size, mode.name)
		r, err := p.measure(ctx, child.command.Process.Pid, duration, mode.name, mode.interval, mode.light)
		lr.Results = append(lr.Results, r)
		if err != nil {
			lr.Error = err.Error()
			return
		}
	}
	var post series
	p.scan(&post, true)
	if !checkSeries(post) {
		lr.Error = "post-measurement known-ID check failed"
		return
	}
	lr.PostVerified = len(p.known)
	return
}

// CPU 来自累计时间差；RSS/Heap 用采样最大值，绝不把它称为真实峰值。
func (p *probe) measure(ctx context.Context, pid int, duration time.Duration, name string, interval time.Duration, light bool) (result, error) {
	r := result{Condition: name, ScheduledSeconds: duration.Seconds()}
	w0, _, _, err := samplePS(pid)
	if err != nil {
		return r, fmt.Errorf("process sampler start failed: %w", err)
	}
	g0, err := goCPU()
	if err != nil {
		return r, fmt.Errorf("client CPU sampler start failed: %w", err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	sampleStop := make(chan struct{})
	var sampleErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			_, wr, gr, err := samplePS(pid)
			if err != nil {
				sampleErr = err
			}
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			r.WhistleRSSMax = max(r.WhistleRSSMax, wr)
			r.GoRSSMax = max(r.GoRSSMax, gr)
			r.GoHeapMax = max(r.GoHeapMax, m.HeapAlloc)
			r.Samples++
			select {
			case <-sampleStop:
				return
			case <-ticker.C:
			}
		}
	}()
	var work sync.WaitGroup
	work.Add(1)
	go func() {
		defer work.Done()
		next := start
		index := 0
		for time.Now().Before(start.Add(duration)) && ctx.Err() == nil {
			if !next.Before(start.Add(duration)) || !waitUntil(ctx, next) {
				return
			}
			if !time.Now().Before(start.Add(duration)) {
				break
			}
			t := time.Now()
			p.read(&r.Foreground, []cached{p.known[index%len(p.known)]}, false)
			r.Foreground.Durations = append(r.Foreground.Durations, float64(time.Since(t))/float64(time.Millisecond))
			index++
			next = next.Add(250 * time.Millisecond)
			for next.Before(time.Now()) {
				r.Foreground.Skipped++
				next = next.Add(250 * time.Millisecond)
			}
		}
	}()
	if interval > 0 {
		work.Add(1)
		go func() {
			defer work.Done()
			next := start
			for time.Now().Before(start.Add(duration)) && ctx.Err() == nil {
				if !next.Before(start.Add(duration)) || !waitUntil(ctx, next) {
					return
				}
				if !time.Now().Before(start.Add(duration)) {
					break
				}
				t := time.Now()
				p.scan(&r.Background, light)
				elapsed := time.Since(t)
				r.Background.Durations = append(r.Background.Durations, float64(elapsed)/float64(time.Millisecond))
				r.Background.Completed++
				if elapsed > interval {
					r.Background.Overruns++
				}
				next = next.Add(interval)
				for next.Before(time.Now()) {
					r.Background.Skipped++
					next = next.Add(interval)
				}
			}
		}()
	}
	// 保留整段空闲时间，baseline 不能只测读完最后一次 detail 的时间。
	waitUntil(ctx, start.Add(duration))
	work.Wait()
	close(sampleStop)
	wg.Wait()
	wall := time.Since(start).Seconds()
	w1, _, _, err := samplePS(pid)
	r.WallSeconds = wall
	r.WhistleCPUSeconds = w1 - w0
	g1, cpuErr := goCPU()
	if cpuErr != nil {
		return r, fmt.Errorf("client CPU sampler failed: %w", cpuErr)
	}
	r.GoCPUSeconds = g1 - g0
	r.WhistleCPUPercent = 100 * r.WhistleCPUSeconds / wall
	r.GoCPUPercent = 100 * r.GoCPUSeconds / wall
	values := append([]float64(nil), r.Foreground.Durations...)
	sort.Float64s(values)
	if len(values) > 0 {
		r.DetailP50 = values[(len(values)-1)*50/100]
		r.DetailP95 = values[(len(values)-1)*95/100]
		r.DetailMax = values[len(values)-1]
	}
	r.Foreground.Durations = nil
	if err != nil || sampleErr != nil {
		return r, fmt.Errorf("process sampling incomplete: %w", errors.Join(err, sampleErr))
	}
	if !checkSeries(r.Foreground) || !checkSeries(r.Background) {
		return r, fmt.Errorf("measurement failure: foreground errors=%d missing=%d invalid=%d cause=%q; background errors=%d missing=%d invalid=%d cause=%q",
			r.Foreground.Errors, r.Foreground.Missing, r.Foreground.Invalid, r.Foreground.Failure,
			r.Background.Errors, r.Background.Missing, r.Background.Invalid, r.Background.Failure)
	}
	return r, nil
}
func waitUntil(ctx context.Context, t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
func samplePS(pid int) (cpu float64, whistleRSS, goRSS uint64, err error) {
	// Darwin ps 的逗号 PID 列表会走全进程枚举，本机可耗时 1s+；分两次单 PID 查询避免采样污染实验。
	var b []byte
	for _, target := range []int{pid, os.Getpid()} {
		part, e := exec.Command("/bin/ps", "-o", "pid=,time=,rss=", "-p", strconv.Itoa(target)).Output()
		if e != nil {
			err = e
			return
		}
		b = append(b, part...)
	}
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		id, _ := strconv.Atoi(f[0])
		kb, _ := strconv.ParseUint(f[2], 10, 64)
		if id == pid {
			cpu, err = parseCPU(f[1])
			whistleRSS = kb * 1024
			found = true
		}
		if id == os.Getpid() {
			goRSS = kb * 1024
		}
	}
	if !found || goRSS == 0 {
		err = errors.New("process sample missing")
	}
	return
}
func parseCPU(s string) (float64, error) {
	parts := strings.Split(s, ":")
	total := 0.0
	for _, p := range parts {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, err
		}
		total = total*60 + n
	}
	return total, nil
}
func goCPU() (float64, error) {
	var r syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
		return 0, err
	}
	return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6, nil
}

// 仅通过本次 exec.Cmd 的 stdin capability 请求退出；Wait 证明直接子进程已退出，绝不按 PID 裸杀。
type ownedWhistle struct {
	command *exec.Cmd
	input   io.WriteCloser
	exited  chan error
}

func (p *ownedWhistle) close() error {
	_, _ = io.WriteString(p.input, "stop\n")
	_ = p.input.Close()
	select {
	case <-p.exited:
		return nil
	case <-time.After(60 * time.Second):
		return errors.New("owned child wait timed out")
	}
}
func startOwnedWhistle(ctx context.Context, workspace string, env []string) (*ownedWhistle, string, error) {
	// npm root -g 是安装发现接口；不把当前机器的全局安装路径写死进脚本。
	root, err := exec.Command("npm", "root", "-g").Output()
	if err != nil {
		return nil, "", errors.New("Whistle discovery failed")
	}
	entry := filepath.Join(strings.TrimSpace(string(root)), "whistle", "index.js")
	js := `const http=require('node:http');const whistle=require(process.argv[1]);const server=http.createServer();process.stdin.on('data',()=>process.exit(0));process.stdin.on('end',()=>process.exit(0));process.stdin.resume();server.listen(0,'127.0.0.1',()=>{const port=server.address().port;whistle({server,port,host:'127.0.0.1',storage:'isolated-benchmark',reqCacheSize:10000,noGlobalPlugins:true,disableAllPlugins:true},function(){process.stdout.write(JSON.stringify({port,pid:process.pid})+'\n')})});`
	cmd := exec.Command("node", "-e", js, entry)
	cmd.Env = env
	cmd.Dir = workspace
	cmd.Stderr = io.Discard
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err = cmd.Start(); err != nil {
		return nil, "", err
	}
	child := &ownedWhistle{command: cmd, input: input, exited: make(chan error, 1)}
	go func() { child.exited <- cmd.Wait() }()
	type ready struct {
		Port int `json:"port"`
		PID  int `json:"pid"`
	}
	done := make(chan ready, 1)
	go func() { var r ready; _ = json.NewDecoder(io.LimitReader(stdout, 4096)).Decode(&r); done <- r }()
	select {
	case r := <-done:
		if r.Port < 1 || r.PID != cmd.Process.Pid {
			return child, "", errors.New("invalid owned readiness")
		}
		return child, fmt.Sprintf("http://127.0.0.1:%d", r.Port), nil
	case <-time.After(30 * time.Second):
		return child, "", errors.New("owned readiness timeout")
	case <-ctx.Done():
		return child, "", ctx.Err()
	}
}
func version(bin string, args ...string) string {
	b, err := exec.Command(bin, args...).Output()
	if err != nil {
		return "unavailable"
	}
	return strings.TrimSpace(string(b))
}
func joinError(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
func must(err error) {
	if err != nil {
		panic(err)
	}
}
