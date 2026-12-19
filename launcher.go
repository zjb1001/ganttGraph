//go:build windows

package main

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"syscall"
)

// 将整个 dist 目录编译进二进制，运行时不再依赖磁盘上的文件
//
//go:embed all:dist
var distFS embed.FS

const (
	preferredPort = 7890 // 使用固定端口，确保 IndexedDB origin 不变（浏览器按 host+port 隔离数据）
	maxPort       = 7910 // 如果首选端口被占用，自动向上尝试
)

// 显式 MIME 表，不读 Windows 注册表（mime.TypeByExtension 会查注册表）
var mimeTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "application/javascript; charset=utf-8",
	".mjs":   "application/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
}

func main() {
	fsys, err := fs.Sub(distFS, "dist")
	if err != nil {
		fmt.Fprintln(os.Stderr, "内嵌 dist 目录读取失败:", err)
		os.Exit(1)
	}

	listen := func(port int) (net.Listener, error) {
		return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	}
	logf := func(format string, args ...any) { fmt.Printf(format, args...) }
	ln, err := listenWithFallback(listen, preferredPort, maxPort, logf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "端口 %d~%d 均被占用，请手动释放端口后重试。\n", preferredPort, maxPort)
		if !isAddrInUse(err) {
			// 并非端口占用（例如系统保留端口段），把真实原因一并打出来
			fmt.Fprintln(os.Stderr, "错误:", err)
		}
		os.Exit(1)
	}

	url := fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	fmt.Printf("Gantt Graph 已启动: %s\n", url)
	fmt.Println("关闭窗口或按 Ctrl+C 退出")
	openBrowser(url)

	if err := http.Serve(ln, newServer(fsys)); err != nil {
		fmt.Fprintln(os.Stderr, "服务器异常退出:", err)
		os.Exit(1)
	}
}

// 从 preferred 开始依次尝试监听端口，占用则向上换一个，直到 max（含）；
// 其他监听错误立即返回
func listenWithFallback(listen func(port int) (net.Listener, error), preferred, max int, logf func(format string, args ...any)) (net.Listener, error) {
	for port := preferred; ; port++ {
		ln, err := listen(port)
		if err == nil {
			return ln, nil
		}
		if !isAddrInUse(err) || port >= max {
			return nil, err
		}
		logf("端口 %d 被占用，尝试 %d...\n", port, port+1)
	}
}

// WSAEADDRINUSE：Windows bind 失败时的 winsock 错误码（实测 net.Listen 返回原始值 10048；
// syscall.EADDRINUSE 是 APPLICATION_ERROR 体系的人造值，与实际错误码不等，不能直接用）
const wsaEADDRINUSE = syscall.Errno(10048)

// 是否为端口占用错误
func isAddrInUse(err error) bool {
	return errors.Is(err, wsaEADDRINUSE)
}

// 用 cmd 的 start 打开默认浏览器，不等待、不阻塞服务器
func openBrowser(url string) {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.Command(comspec, "/d", "/c", "start", "", url)
	if err := cmd.Start(); err != nil {
		fmt.Printf("无法自动打开浏览器，请手动访问: %s\n", url)
	}
}

// 清理请求路径：统一分隔符、根化后中和 ..，得到 fs.FS 可用的相对路径
func cleanPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "." {
		return ""
	}
	return p
}

func newServer(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// r.URL.Path 已由 net/http 做百分号解码，查询串在 URL.Path 之外
		name := cleanPath(r.URL.Path)
		if name == "" {
			name = "index.html" // '/' 映射到 index.html
		}
		if st, err := fs.Stat(fsys, name); err == nil && st.IsDir() {
			name = path.Join(name, "index.html") // 目录则取其中的 index.html
		}
		if _, err := fs.Stat(fsys, name); err != nil {
			name = "index.html" // 目标不存在时回退到根 index.html（单页应用兜底）
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			// 文件存在但读取失败
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("500 Internal Server Error"))
			return
		}
		w.Header().Set("Content-Type", contentType(name))
		// 显式设置 Content-Length，避免 net/http 对大文件改用 chunked 编码
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
}

// 按扩展名（忽略大小写）查 MIME，未收录的一律 octet-stream
func contentType(name string) string {
	if ct, ok := mimeTypes[strings.ToLower(path.Ext(name))]; ok {
		return ct
	}
	return "application/octet-stream"
}
