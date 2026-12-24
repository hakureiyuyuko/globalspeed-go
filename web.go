package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web
var webAssets embed.FS

// ---------------------------------------------------------------------------
// 状态模型（对应原 Python app.py 的 PING / TEST 全局状态）
// ---------------------------------------------------------------------------
type pingRuntime struct {
	running bool
	done    int
	total   int
	results map[string]PingResult
}

type testRuntime struct {
	running    bool
	phase      string
	errMsg     any // nil 或 string
	node       *nodeJSON
	mode       string
	samples    []Sample
	down       *phaseJSON
	up         *phaseJSON
	elapsed    float64
	step       string
	warmupMs   int
	durationMs int
	stop       atomic.Bool
}

type testSnapshot struct {
	Running    bool        `json:"running"`
	Phase      string      `json:"phase"`
	Error      any         `json:"error"`
	Node       *nodeJSON   `json:"node"`
	Mode       string      `json:"mode"`
	Samples    []Sample    `json:"samples"`
	Down       *phaseJSON  `json:"down"`
	Up         *phaseJSON  `json:"up"`
	Elapsed    float64     `json:"elapsed"`
	Step       string      `json:"step"`
	WarmupMs   int         `json:"warmup_ms"`
	DurationMs int         `json:"duration_ms"`
}

type testReq struct {
	ID          int    `json:"id"`
	Mode        string `json:"mode"`
	WarmupMs    int    `json:"warmup_ms"`
	DurationMs  int    `json:"duration_ms"`
	ThreadsDown int    `json:"threads_down"`
	ThreadsUp   int    `json:"threads_up"`
	Bandwidth   int    `json:"bandwidth"`
	Model       string `json:"model"`
}

type webServer struct {
	addr string
	port int

	nodesMu sync.RWMutex
	nodes   []Node

	pingMu sync.Mutex
	ping   pingRuntime

	testMu sync.Mutex
	test   testRuntime
}

func newWebServer(addr string, nodes []Node) *webServer {
	return &webServer{
		addr:  addr,
		nodes: nodes,
		ping:  pingRuntime{results: map[string]PingResult{}},
		test:  testRuntime{phase: "idle", errMsg: nil, mode: "both", samples: []Sample{}},
	}
}

// ---------------------------------------------------------------------------
// HTTP 辅助
// ---------------------------------------------------------------------------
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func readJSONBody(r *http.Request, v any) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(raw) == 0 {
		return
	}
	_ = json.Unmarshal(raw, v)
}

// ---------------------------------------------------------------------------
// 路由
// ---------------------------------------------------------------------------
func (s *webServer) handle(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/" || p == "/index.html" || strings.HasPrefix(p, "/ui/") || p == "/favicon.ico":
		s.handleStatic(w, r)
	case p == "/api/nodes":
		s.handleNodes(w, r)
	case p == "/api/nodes/refresh":
		s.handleNodesRefresh(w, r)
	case p == "/api/ipinfo":
		info := detectIPInfo()
		writeJSON(w, http.StatusOK, info)
	case p == "/api/match":
		s.handleMatch(w, r)
	case p == "/api/ping/start":
		s.handlePingStart(w, r)
	case p == "/api/ping/status":
		writeJSON(w, http.StatusOK, s.pingSnapshot())
	case p == "/api/test/start":
		s.handleTestStart(w, r)
	case p == "/api/test/stop":
		s.stopTest()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case p == "/api/test/status":
		writeJSON(w, http.StatusOK, s.testSnapshot())
	case p == "/api/state":
		s.nodesMu.RLock()
		n := len(s.nodes)
		s.nodesMu.RUnlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"nodes": n, "imei": loadIMEI(), "version": version, "port": s.port,
			"running": s.testSnapshot(),
		})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

var staticTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "application/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".svg":  "image/svg+xml",
	".png":  "image/png",
	".json": "application/json; charset=utf-8",
	".ico":  "image/x-icon",
}

func (s *webServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/favicon.ico" {
		// 直接用内嵌 SVG 图标响应，避免 404
		if b, err := webAssets.ReadFile("web/icon.svg"); err == nil {
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Write(b)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var name string
	switch {
	case p == "/" || p == "/index.html":
		name = "web/index.html"
	case strings.HasPrefix(p, "/ui/"):
		rel := strings.TrimPrefix(p, "/ui/")
		rel = path.Clean("/" + rel)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" || strings.Contains(rel, "..") {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
			return
		}
		name = "web/" + rel
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	data, err := webAssets.ReadFile(name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	ctype := staticTypes[strings.ToLower(filepath.Ext(name))]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ---------------------------------------------------------------------------
// 节点接口
// ---------------------------------------------------------------------------
func (s *webServer) handleNodes(w http.ResponseWriter, r *http.Request) {
	s.nodesMu.RLock()
	nodes := s.nodes
	s.nodesMu.RUnlock()
	if nodes == nil {
		nodes = []Node{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(nodes), "nodes": nodes})
}

func (s *webServer) handleNodesRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST only"})
		return
	}
	ns, err := refreshNodes()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := ns[:0]
	for _, n := range ns {
		if strings.TrimSpace(n.HostIP) == "" {
			continue
		}
		if n.Port == "" {
			n.Port = "65499"
		}
		n.ID = len(out)
		out = append(out, n)
	}
	s.nodesMu.Lock()
	s.nodes = out
	s.nodesMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(out)})
}

// ---------------------------------------------------------------------------
// 节点匹配（按出口 IP / 归属地 / 运营商）
// ---------------------------------------------------------------------------
type candView struct {
	ID       *int   `json:"id"`
	HostIP   string `json:"hostip"`
	Port     string `json:"port"`
	Hostname string `json:"hostname"`
	Pname    string `json:"pname"`
	City     string `json:"city"`
	HostID   string `json:"hostid"`
}

func (s *webServer) handleMatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET only"})
		return
	}
	q := r.URL.Query()
	ip := q.Get("ip")
	province := q.Get("province")
	city := q.Get("city")
	oper := q.Get("oper")

	cands, err := matchServers(ip, province, city, oper, 12*time.Second)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "candidates": []candView{}})
		return
	}
	s.nodesMu.RLock()
	index := make(map[string]int, len(s.nodes))
	for _, n := range s.nodes {
		index[n.HostIP+"|"+n.Port] = n.ID
	}
	s.nodesMu.RUnlock()

	out := make([]candView, 0, len(cands))
	for _, c := range cands {
		port := c.Port
		if port == "" {
			port = "65499"
		}
		cv := candView{
			HostIP: c.HostIP, Port: port, Hostname: c.Hostname,
			Pname: c.Pname, City: c.City, HostID: c.HostID,
		}
		if id, ok := index[c.HostIP+"|"+port]; ok {
			v := id
			cv.ID = &v
		}
		out = append(out, cv)
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": out})
}

// ---------------------------------------------------------------------------
// 批量延迟探测
// ---------------------------------------------------------------------------
func (s *webServer) pingSnapshot() map[string]any {
	s.pingMu.Lock()
	defer s.pingMu.Unlock()
	res := make(map[string]PingResult, len(s.ping.results))
	for k, v := range s.ping.results {
		res[k] = v
	}
	return map[string]any{
		"running": s.ping.running, "done": s.ping.done,
		"total": s.ping.total, "results": res,
	}
}

func (s *webServer) handlePingStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST only"})
		return
	}
	var req struct {
		IDs     []int   `json:"ids"`
		Count   int     `json:"count"`
		Timeout float64 `json:"timeout"`
	}
	readJSONBody(r, &req)
	if req.Count < 1 {
		req.Count = 2
	}
	if req.Timeout <= 0 {
		req.Timeout = 1.5
	}

	s.nodesMu.RLock()
	nodes := s.nodes
	s.nodesMu.RUnlock()
	if len(req.IDs) == 0 {
		for _, n := range nodes {
			req.IDs = append(req.IDs, n.ID)
		}
	}
	type target struct {
		id   int
		host string
		port int
	}
	targets := make([]target, 0, len(req.IDs))
	for _, id := range req.IDs {
		if id < 0 || id >= len(nodes) {
			continue
		}
		n := nodes[id]
		targets = append(targets, target{id: n.ID, host: n.HostIP, port: portOf(n)})
	}

	s.pingMu.Lock()
	if s.ping.running {
		s.pingMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "延迟探测正在进行"})
		return
	}
	s.ping.running = true
	s.ping.done = 0
	s.ping.total = len(targets)
	s.ping.results = map[string]PingResult{}
	s.pingMu.Unlock()

	go func() {
		jobs := make(chan target)
		var wg sync.WaitGroup
		workers := 64
		if len(targets) < workers {
			workers = len(targets)
		}
		tck := time.Duration(req.Timeout * float64(time.Second))
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for t := range jobs {
					r := tcpRTT(t.host, t.port, req.Count, tck)
					s.pingMu.Lock()
					s.ping.results[strconv.Itoa(t.id)] = r
					s.ping.done++
					s.pingMu.Unlock()
				}
			}()
		}
		for _, t := range targets {
			jobs <- t
		}
		close(jobs)
		wg.Wait()
		s.pingMu.Lock()
		s.ping.running = false
		s.pingMu.Unlock()
	}()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "error": nil})
}

// ---------------------------------------------------------------------------
// 测速
// ---------------------------------------------------------------------------
func (s *webServer) testSnapshot() testSnapshot {
	s.testMu.Lock()
	defer s.testMu.Unlock()
	samples := s.test.samples
	if len(samples) > 400 {
		samples = samples[len(samples)-400:]
	}
	if samples == nil {
		samples = []Sample{}
	}
	snap := testSnapshot{
		Running: s.test.running, Phase: s.test.phase, Error: s.test.errMsg,
		Node: s.test.node, Mode: s.test.mode, Samples: append([]Sample{}, samples...),
		Down: s.test.down, Up: s.test.up, Elapsed: s.test.elapsed, Step: s.test.step,
		WarmupMs: s.test.warmupMs, DurationMs: s.test.durationMs,
	}
	return snap
}

func (s *webServer) handleTestStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST only"})
		return
	}
	var req testReq
	readJSONBody(r, &req)

	s.nodesMu.RLock()
	nodes := s.nodes
	s.nodesMu.RUnlock()
	if req.ID < 0 || req.ID >= len(nodes) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "节点不存在"})
		return
	}
	if req.Mode != "down" && req.Mode != "up" && req.Mode != "both" {
		req.Mode = "both"
	}
	if req.WarmupMs <= 0 {
		req.WarmupMs = 2000
	}
	if req.DurationMs <= 0 {
		req.DurationMs = 8000
	}
	if req.ThreadsDown < 1 {
		req.ThreadsDown = 8
	}
	if req.ThreadsUp < 1 {
		req.ThreadsUp = 4
	}
	if req.Bandwidth <= 0 {
		req.Bandwidth = 200
	}
	if req.Model == "" {
		req.Model = "Android"
	}
	node := nodes[req.ID]
	nt := &nodeJSON{
		ID: node.ID, Hostname: node.Hostname, Pname: node.Pname,
		Oper: node.Oper, HostIP: node.HostIP, Port: node.Port,
	}

	s.testMu.Lock()
	if s.test.running {
		s.testMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "已有测速正在进行"})
		return
	}
	s.test.stop.Store(false)
	s.test.running = true
	s.test.phase = "starting"
	s.test.errMsg = nil
	s.test.node = nt
	s.test.mode = req.Mode
	s.test.samples = []Sample{}
	s.test.down = nil
	s.test.up = nil
	s.test.elapsed = 0
	s.test.step = "准备测速…"
	s.test.warmupMs = req.WarmupMs
	s.test.durationMs = req.DurationMs
	s.testMu.Unlock()

	go s.runTest(req, node)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "error": nil})
}

func (s *webServer) stopTest() {
	s.testMu.Lock()
	s.test.step = "正在停止…"
	s.testMu.Unlock()
	s.test.stop.Store(true)
}

func (s *webServer) setTestStep(step, phase string) {
	s.testMu.Lock()
	s.test.step = step
	if phase != "" {
		s.test.phase = phase
	}
	s.testMu.Unlock()
}

func (s *webServer) runTest(req testReq, node Node) {
	host, port := node.HostIP, portOf(node)
	started := time.Now()
	var uuid string

	fail := func(err error) {
		s.testMu.Lock()
		s.test.running = false
		s.test.phase = "error"
		s.test.errMsg = err.Error()
		s.test.step = "测速失败"
		s.test.elapsed = round2(time.Since(started).Seconds())
		s.testMu.Unlock()
	}

	s.setTestStep("正在向节点申请测速会话…", "connecting")
	var err error
	uuid, err = sessionOpen(host, port, req.Bandwidth, req.Model, 4*time.Second)
	if err != nil {
		fail(err)
		return
	}

	onSample := func(smp Sample, elapsedMs int) {
		s.testMu.Lock()
		s.test.samples = append(s.test.samples, smp)
		if len(s.test.samples) > 800 {
			s.test.samples = s.test.samples[len(s.test.samples)-800:]
		}
		s.test.elapsed = round2(float64(elapsedMs) / 1000)
		s.testMu.Unlock()
	}

	if req.Mode == "down" || req.Mode == "both" {
		s.setTestStep("下行测速中…", "down")
		d := runTransfer(host, port, false, uuid, req.ThreadsDown, req.WarmupMs, req.DurationMs, &s.test.stop, onSample)
		s.testMu.Lock()
		s.test.down = phaseToJSON(d)
		s.testMu.Unlock()
		if !s.test.stop.Load() {
			time.Sleep(300 * time.Millisecond)
		}
	}

	if (req.Mode == "up" || req.Mode == "both") && !s.test.stop.Load() {
		s.setTestStep("上行测速中…", "up")
		u := runTransfer(host, port, true, uuid, req.ThreadsUp, req.WarmupMs, req.DurationMs, &s.test.stop, onSample)
		s.testMu.Lock()
		s.test.up = phaseToJSON(u)
		s.testMu.Unlock()
		if !s.test.stop.Load() {
			time.Sleep(200 * time.Millisecond)
		}
	}

	s.setTestStep("正在结束会话…", "finishing")
	if uuid != "" {
		sessionClose(host, port, uuid)
	}
	s.testMu.Lock()
	s.test.running = false
	s.test.phase = "done"
	s.test.step = "测速完成"
	s.test.elapsed = round2(time.Since(started).Seconds())
	s.testMu.Unlock()
}

// ---------------------------------------------------------------------------
// 启动浏览器 / Web 服务
// ---------------------------------------------------------------------------
func openBrowserWindow(url string) {
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge"} {
		if bin, err := exec.LookPath(name); err == nil {
			args := []string{
				"--app=" + url, "--class=GlobalSpeedTest",
				"--window-size=1180,800", "--window-position=120,80",
				"--no-first-run", "--no-default-browser-check",
			}
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				args = append(args, "--user-data-dir="+filepath.Join(home, ".config", "globalspeed-pc-chrome"))
			}
			cmd := exec.Command(bin, args...)
			if err := cmd.Start(); err == nil {
				_ = cmd.Process.Release()
				return
			}
		}
	}
	if p, err := exec.LookPath("xdg-open"); err == nil {
		if cmd := exec.Command(p, url); cmd.Start() == nil {
			_ = cmd.Process.Release()
		}
	}
}

func cmdWeb(args []string) int {
	fs := newFS("web")
	addr := fs.String("addr", "127.0.0.1", "监听地址（默认仅本机 127.0.0.1）")
	port := fs.Int("port", 18765, "监听端口（被占用时自动 +1 尝试到 +19）")
	noBrowser := fs.Bool("no-browser", false, "不自动打开浏览器窗口（服务器 / 无头模式）")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "用法：gnt-go web [--addr 127.0.0.1] [--port 18765] [--no-browser]")
		fmt.Fprintln(os.Stderr, "  启动本地网页版（内嵌界面），默认自动用 Chrome --app 打开独立窗口。")
		fs.PrintDefaults()
	}
	if code := doParse(fs, args); code >= 0 {
		return code
	}

	nodes, c := mustLoadNodes()
	if c >= 0 {
		return c
	}

	srv := newWebServer(*addr, nodes)
	var ln net.Listener
	var err error
	listenPort := *port
	for p := *port; p < *port+20; p++ {
		ln, err = net.Listen("tcp", net.JoinHostPort(*addr, strconv.Itoa(p)))
		if err == nil {
			listenPort = p
			break
		}
	}
	if ln == nil {
		eprint("无法监听端口 %d 起：%v\n", *port, err)
		return 1
	}
	srv.port = listenPort

	hostForURL := *addr
	if hostForURL == "0.0.0.0" || hostForURL == "::" || hostForURL == "" {
		hostForURL = "127.0.0.1"
	}
	url := fmt.Sprintf("http://%s:%d/", hostForURL, listenPort)
	fmt.Printf("GNT_READY %s\n", url)

	if !*noBrowser {
		go func() {
			time.Sleep(150 * time.Millisecond)
			openBrowserWindow(url)
		}()
	}

	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(srv.handle),
		ReadHeaderTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		srv.stopTest()
		_ = httpSrv.Close()
	}()

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		eprint("HTTP 服务错误：%v\n", err)
		return 1
	}
	return 0
}
