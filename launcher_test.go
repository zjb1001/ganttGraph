//go:build windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

// ---------------- 测试用假 dist ----------------

var (
	rootIndex = []byte("<html>ROOT-INDEX</html>")
	subIndex  = []byte("<html>SUB-INDEX</html>")
	appJS     = []byte("console.log('APP-JS');")
	styleCSS  = []byte("body{color:#STYLE}")
	upJS      = []byte("console.log('UPPER-JS');")
	dataJSON  = []byte(`{"name":"DATA-JSON"}`)
	logoPNG   = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	fontWoff2 = []byte("WOFF2-FONT-DATA")
	blobXYZ   = []byte("UNKNOWN-EXT-DATA")
	// 超过 net/http 的缓冲阈值（2 KB），用来验证 Content-Length 是显式设置的而不是 net/http 自动补的
	bigBlob = bytes.Repeat([]byte("0123456789abcdef"), 32*1024) // 512 KB
)

// 内容各不相同，便于逐字节断言；目录下的文件使 MapFS 能合成出 sub/、assets/、noidx/ 等目录
var fakeDistFS = fstest.MapFS{
	"index.html":       {Data: rootIndex},
	"assets/app.js":    {Data: appJS},
	"assets/style.css": {Data: styleCSS},
	"assets/UP.JS":     {Data: upJS},
	"data.json":        {Data: dataJSON},
	"img/logo.png":     {Data: logoPNG},
	"fonts/f.woff2":    {Data: fontWoff2},
	"misc/blob.xyz":    {Data: blobXYZ},
	"sub/index.html":   {Data: subIndex},
	"noidx/keep.txt":   {Data: []byte("NO-INDEX-DIR")},
	"big/data.bin":     {Data: bigBlob},
}

// ---------------- newServer ----------------

// startServer 把 newServer 挂到真实的 httptest.Server 上（覆盖 HEAD 剥离正文等真实传输行为）
func startServer(t *testing.T, fsys fs.FS) string {
	t.Helper()
	ts := httptest.NewServer(newServer(fsys))
	t.Cleanup(ts.Close)
	return ts.URL
}

// doRequest 发送真实 HTTP 请求并读全响应体；关闭压缩，避免 transport 干预 Content-Length
func doRequest(t *testing.T, baseURL, method, target string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, err := http.NewRequest(method, baseURL+target, nil)
	if err != nil {
		t.Fatalf("构造请求 %s %s 失败: %v", method, target, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("请求 %s %s 失败: %v", method, target, err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取 %s %s 响应体失败: %v", method, target, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("关闭 %s %s 响应体失败: %v", method, target, err)
	}
	return resp, body
}

// checkFileResponse 断言一次静态文件响应：状态 200、Content-Type、逐字节正文，
// 且带 Content-Length、无 Transfer-Encoding、无缓存类响应头
func checkFileResponse(t *testing.T, method, target string, resp *http.Response, body, wantBody []byte, wantCT string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("%s %s: 状态码 = %d, 期望 %d", method, target, resp.StatusCode, http.StatusOK)
	}
	if got := resp.Header.Get("Content-Type"); got != wantCT {
		t.Errorf("%s %s: Content-Type = %q, 期望 %q", method, target, got, wantCT)
	}
	if resp.TransferEncoding != nil {
		t.Errorf("%s %s: 不应有 Transfer-Encoding, 实际 %v", method, target, resp.TransferEncoding)
	}
	if resp.ContentLength != int64(len(wantBody)) {
		t.Errorf("%s %s: Content-Length = %d, 期望正文大小 %d", method, target, resp.ContentLength, len(wantBody))
	}
	for _, h := range []string{"Cache-Control", "ETag", "Last-Modified"} {
		if got := resp.Header.Get(h); got != "" {
			t.Errorf("%s %s: 不应有 %s 头, 实际 %q", method, target, h, got)
		}
	}
	if !bytes.Equal(body, wantBody) {
		t.Errorf("%s %s: 响应体不匹配\n got: %q\nwant: %q", method, target, body, wantBody)
	}
}

// 行为 1、2、6、7：静态文件 + MIME + 查询串 + 反斜杠
func TestNewServerServesFiles(t *testing.T) {
	base := startServer(t, fakeDistFS)
	tests := []struct {
		name     string
		target   string
		wantCT   string
		wantBody []byte
	}{
		{"根路径映射到 index.html", "/", "text/html; charset=utf-8", rootIndex},
		{"直接请求 index.html", "/index.html", "text/html; charset=utf-8", rootIndex},
		{"js", "/assets/app.js", "application/javascript; charset=utf-8", appJS},
		{"css", "/assets/style.css", "text/css; charset=utf-8", styleCSS},
		{"json", "/data.json", "application/json; charset=utf-8", dataJSON},
		{"png", "/img/logo.png", "image/png", logoPNG},
		{"woff2", "/fonts/f.woff2", "font/woff2", fontWoff2},
		{"未收录扩展名按 octet-stream", "/misc/blob.xyz", "application/octet-stream", blobXYZ},
		{"大写扩展名命中小写 MIME", "/assets/UP.JS", "application/javascript; charset=utf-8", upJS},
		{"查询串被忽略", "/assets/app.js?v=1&x=2", "application/javascript; charset=utf-8", appJS},
		{"反斜杠分隔符解码后命中文件", "/assets%5Capp.js", "application/javascript; charset=utf-8", appJS},
		{"大于 2KB 的文件显式带 Content-Length", "/big/data.bin", "application/octet-stream", bigBlob},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := doRequest(t, base, http.MethodGet, tt.target)
			checkFileResponse(t, http.MethodGet, tt.target, resp, body, tt.wantBody, tt.wantCT)
		})
	}
}

// 行为 3：目录请求取其中的 index.html，没有则回落根 index.html
func TestNewServerDirectoryIndex(t *testing.T) {
	base := startServer(t, fakeDistFS)
	tests := []struct {
		name     string
		target   string
		wantBody []byte
	}{
		{"目录不带斜杠返回其中 index.html", "/sub", subIndex},
		{"目录带斜杠返回其中 index.html", "/sub/", subIndex},
		{"无 index 的目录回落根 index.html", "/noidx", rootIndex},
		{"无 index 的目录带斜杠同样回落", "/noidx/", rootIndex},
		{"无 index.html 的 assets/ 回落根 index.html", "/assets/", rootIndex},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := doRequest(t, base, http.MethodGet, tt.target)
			checkFileResponse(t, http.MethodGet, tt.target, resp, body, tt.wantBody, "text/html; charset=utf-8")
		})
	}
}

// 行为 4：任意不存在路径兜底到根 index.html（单页应用）
func TestNewServerSPAFallback(t *testing.T) {
	base := startServer(t, fakeDistFS)
	for _, target := range []string{"/no/such/page", "/deep/a/b/c"} {
		t.Run(target, func(t *testing.T) {
			resp, body := doRequest(t, base, http.MethodGet, target)
			checkFileResponse(t, http.MethodGet, target, resp, body, rootIndex, "text/html; charset=utf-8")
		})
	}
}

// 行为 5：路径穿越不能拿到 dist 之外的内容（go.mod 在 dist 外，任何穿越都应回落 index.html）
func TestNewServerBlocksPathTraversal(t *testing.T) {
	base := startServer(t, fakeDistFS)
	for _, target := range []string{
		"/../go.mod",
		"/..%2f..%2fgo.mod",
		"/assets/..%5c..%5cgo.mod",
		"/%2e%2e%2fgo.mod",
		"/sub/../../go.mod",
	} {
		t.Run(target, func(t *testing.T) {
			resp, body := doRequest(t, base, http.MethodGet, target)
			checkFileResponse(t, http.MethodGet, target, resp, body, rootIndex, "text/html; charset=utf-8")
		})
	}
}

// 行为 9：HEAD 有真实传输层剥离正文；POST 不限方法照样返回文件
func TestNewServerHeadAndPost(t *testing.T) {
	base := startServer(t, fakeDistFS)

	t.Run("HEAD 状态 200 且带文件大小但无正文", func(t *testing.T) {
		for _, c := range []struct {
			target   string
			wantFile []byte
		}{
			{"/", rootIndex},
			{"/assets/app.js", appJS},
		} {
			resp, body := doRequest(t, base, http.MethodHead, c.target)
			if resp.StatusCode != http.StatusOK {
				t.Errorf("HEAD %s: 状态码 = %d, 期望 %d", c.target, resp.StatusCode, http.StatusOK)
			}
			if resp.ContentLength != int64(len(c.wantFile)) {
				t.Errorf("HEAD %s: Content-Length = %d, 期望文件大小 %d", c.target, resp.ContentLength, len(c.wantFile))
			}
			if len(body) != 0 {
				t.Errorf("HEAD %s: 期望空正文, 实际 %d 字节: %q", c.target, len(body), body)
			}
		}
	})

	t.Run("POST 也返回文件", func(t *testing.T) {
		resp, body := doRequest(t, base, http.MethodPost, "/assets/app.js")
		checkFileResponse(t, http.MethodPost, "/assets/app.js", resp, body, appJS, "application/javascript; charset=utf-8")
	})
}

// ---------------- 读取失败返回 500 的假文件系统 ----------------

// errInfo：普通文件 FileInfo，读取由 errFile 失败
type errInfo struct{ name string }

func (i errInfo) Name() string       { return i.name }
func (i errInfo) Size() int64        { return 42 }
func (i errInfo) Mode() fs.FileMode  { return 0o444 }
func (i errInfo) ModTime() time.Time { return time.Time{} }
func (i errInfo) IsDir() bool        { return false }
func (i errInfo) Sys() any           { return nil }

// errFile：Stat 成功但 Read 永远失败
type errFile struct{ name string }

func (f errFile) Stat() (fs.FileInfo, error) { return errInfo{name: f.name}, nil }
func (f errFile) Read([]byte) (int, error)   { return 0, errors.New("disk read error") }
func (f errFile) Close() error               { return nil }

// errFS：任何合法路径都能打开，但读取必然失败
type errFS struct{}

func (errFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errors.New("invalid path")}
	}
	return errFile{name: name}, nil
}

// 行为 10：文件存在但读取失败时返回 500 与纯文本错误体
func TestNewServerReadFailureReturns500(t *testing.T) {
	base := startServer(t, errFS{})
	resp, body := doRequest(t, base, http.MethodGet, "/broken.txt")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusInternalServerError)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, 期望 %q", got, "text/plain; charset=utf-8")
	}
	if resp.TransferEncoding != nil {
		t.Errorf("不应有 Transfer-Encoding, 实际 %v", resp.TransferEncoding)
	}
	wantBody := []byte("500 Internal Server Error")
	if !bytes.Equal(body, wantBody) {
		t.Errorf("响应体 = %q, 期望 %q", body, wantBody)
	}
}

// ---------------- listenWithFallback ----------------

// Windows 上 net.Listen 端口占用的真实错误码（WSAEADDRINUSE）
var testAddrInUse = syscall.Errno(10048)

// fakeListener：只携带端口号的 net.Listener 桩，不真正监听
type fakeListener struct{ port int }

func (l fakeListener) Accept() (net.Conn, error) {
	return nil, errors.New("fakeListener 不支持 Accept")
}
func (l fakeListener) Close() error { return nil }
func (l fakeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: l.port}
}

func listenerPort(ln net.Listener) int {
	return ln.Addr().(*net.TCPAddr).Port
}

// recordLogs 捕获 logf 的格式串与参数，用 fmt.Sprintf 还原成最终文本
func recordLogs(dst *[]string) func(format string, args ...any) {
	return func(format string, args ...any) {
		*dst = append(*dst, fmt.Sprintf(format, args...))
	}
}

// fakeListen：occupied(port) 返回非 nil 时该端口视为被占用，否则返回绑定该端口号的假 listener
func fakeListen(occupied func(port int) error) func(port int) (net.Listener, error) {
	return func(port int) (net.Listener, error) {
		if err := occupied(port); err != nil {
			return nil, err
		}
		return fakeListener{port: port}, nil
	}
}

// 行为 11-14
func TestListenWithFallback(t *testing.T) {
	t.Run("首选端口空闲直接成功且不记日志", func(t *testing.T) {
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(int) error { return nil }), 7890, 7910, recordLogs(&logs))
		if err != nil {
			t.Fatalf("期望成功, 实际错误: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		if got := listenerPort(ln); got != 7890 {
			t.Errorf("端口 = %d, 期望 7890", got)
		}
		if len(logs) != 0 {
			t.Errorf("不应产生日志, 实际: %q", logs)
		}
	})

	t.Run("连续占用时依次向上回退并记录每次尝试", func(t *testing.T) {
		busy := map[int]error{7890: testAddrInUse, 7891: testAddrInUse}
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(port int) error { return busy[port] }), 7890, 7910, recordLogs(&logs))
		if err != nil {
			t.Fatalf("期望成功, 实际错误: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		if got := listenerPort(ln); got != 7892 {
			t.Errorf("端口 = %d, 期望 7892", got)
		}
		want := []string{
			"端口 7890 被占用，尝试 7891...\n",
			"端口 7891 被占用，尝试 7892...\n",
		}
		if len(logs) != len(want) {
			t.Fatalf("日志条数 = %d, 期望 %d, 实际: %q", len(logs), len(want), logs)
		}
		for i := range want {
			if logs[i] != want[i] {
				t.Errorf("日志[%d] = %q, 期望 %q", i, logs[i], want[i])
			}
		}
	})

	t.Run("最后一个端口可用则成功", func(t *testing.T) {
		// 7890..7909 占用，7910（含 max）空闲
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(port int) error {
			if port < 7910 {
				return testAddrInUse
			}
			return nil
		}), 7890, 7910, recordLogs(&logs))
		if err != nil {
			t.Fatalf("期望成功, 实际错误: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		if got := listenerPort(ln); got != 7910 {
			t.Errorf("端口 = %d, 期望 7910", got)
		}
		if len(logs) != 20 {
			t.Errorf("日志条数 = %d, 期望 20, 实际: %q", len(logs), logs)
		}
	})

	t.Run("范围内全部占用时报错且不再多记日志", func(t *testing.T) {
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(int) error { return testAddrInUse }), 7890, 7910, recordLogs(&logs))
		if err == nil {
			_ = ln.Close()
			t.Fatal("期望返回错误, 实际成功")
		}
		if !errors.Is(err, testAddrInUse) {
			t.Errorf("错误 = %v, 期望是端口占用错误", err)
		}
		// 7890..7909 各记一条（20 条），7910 已到 max 直接返回不再记
		if len(logs) != 20 {
			t.Errorf("日志条数 = %d, 期望 20, 实际: %q", len(logs), logs)
		}
	})

	t.Run("非占用错误立即返回且不记日志", func(t *testing.T) {
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(int) error { return syscall.Errno(10013) }), 7890, 7910, recordLogs(&logs))
		if err == nil {
			_ = ln.Close()
			t.Fatal("期望返回错误, 实际成功")
		}
		if !errors.Is(err, syscall.Errno(10013)) {
			t.Errorf("错误 = %v, 期望保留原始错误", err)
		}
		if len(logs) != 0 {
			t.Errorf("不应产生日志, 实际: %q", logs)
		}
	})

	t.Run("普通错误立即返回且不记日志", func(t *testing.T) {
		boom := errors.New("firewall blocked bind")
		var logs []string
		ln, err := listenWithFallback(fakeListen(func(int) error { return boom }), 7890, 7910, recordLogs(&logs))
		if err == nil {
			_ = ln.Close()
			t.Fatal("期望返回错误, 实际成功")
		}
		if !errors.Is(err, boom) {
			t.Errorf("错误 = %v, 期望保留原始错误", err)
		}
		if len(logs) != 0 {
			t.Errorf("不应产生日志, 实际: %q", logs)
		}
	})
}

// 行为 15：真实端口回归——真实 net.Listen 的端口占用错误必须被识别为 WSAEADDRINUSE(10048)
// 并触发回退；若实现误用 syscall.EADDRINUSE 判定，此测试会因立即返回错误而失败
func TestListenWithFallbackRealPortOccupied(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("占住临时端口失败: %v", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	occupiedPort := listenerPort(blocker)

	var logs []string
	listen := func(port int) (net.Listener, error) {
		return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	}
	ln, err := listenWithFallback(listen, occupiedPort, occupiedPort+5, recordLogs(&logs))
	if err != nil {
		t.Fatalf("首选端口 %d 被占用后期望回退到 %d 成功, 实际错误: %v", occupiedPort, occupiedPort+1, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := listenerPort(ln)
	// 不假设"被占端口 + 1"一定空闲（出站连接可能临时占着它）：
	// 只要求落在尝试区间内，且"被占用"日志条数与跳过的端口数一致
	if got <= occupiedPort || got > occupiedPort+5 {
		t.Errorf("端口 = %d, 期望在 %d~%d 之间 (日志: %q)", got, occupiedPort+1, occupiedPort+5, logs)
	}
	if len(logs) != got-occupiedPort {
		t.Errorf("日志条数 = %d, 期望 %d (= 跳过的端口数), 实际: %q", len(logs), got-occupiedPort, logs)
	}
	for _, line := range logs {
		if !strings.Contains(line, "被占用") {
			t.Errorf("日志应全部是\"被占用\"提示, 实际: %q", logs)
			break
		}
	}
}

// ---------------- cleanPath / contentType ----------------

func TestCleanPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"空串", "", ""},
		{"单个点归为根", ".", ""},
		{"单个两点被中和", "..", ""},
		{"向上越出根被中和", "../..", ""},
		{"根斜杠", "/", ""},
		{"前导斜杠被去掉", "/index.html", "index.html"},
		{"尾随斜杠被去掉", "sub/", "sub"},
		{"普通多级路径保留", "assets/app.js", "assets/app.js"},
		{"反斜杠统一为正斜杠", `assets\app.js`, "assets/app.js"},
		{"点段收敛", "sub/../index.html", "index.html"},
		{"越界点段被钳回根", "a/../../b", "b"},
		{"反斜杠点段同样钳回根", `..\..\x`, "x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanPath(tt.in); got != tt.want {
				t.Errorf("cleanPath(%q) = %q, 期望 %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestContentType(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"html", "index.html", "text/html; charset=utf-8"},
		{"js", "assets/app.js", "application/javascript; charset=utf-8"},
		{"mjs", "chunk.mjs", "application/javascript; charset=utf-8"},
		{"css", "style.css", "text/css; charset=utf-8"},
		{"json", "data.json", "application/json; charset=utf-8"},
		{"svg", "icon.svg", "image/svg+xml"},
		{"png", "img/logo.png", "image/png"},
		{"jpg", "photo.jpg", "image/jpeg"},
		{"ico", "favicon.ico", "image/x-icon"},
		{"woff", "f.woff", "font/woff"},
		{"woff2", "f.woff2", "font/woff2"},
		{"大写扩展名忽略大小写", "UP.JS", "application/javascript; charset=utf-8"},
		{"大写扩展名混合大小写", "STYLE.CSS", "text/css; charset=utf-8"},
		{"未收录扩展名", "blob.xyz", "application/octet-stream"},
		{"无扩展名", "README", "application/octet-stream"},
		{"空串", "", "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contentType(tt.in); got != tt.want {
				t.Errorf("contentType(%q) = %q, 期望 %q", tt.in, got, tt.want)
			}
		})
	}
}
