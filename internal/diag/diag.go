// Package diag 提供内存自诊断（排查期临时设施）：每 30s 采样进程内存与
// Go 堆写入 ~/.local/state/bao/mem.log，并在 127.0.0.1:19666 暴露 pprof
// （heap/goroutine 剖析），用于定位长周期使用下的内存增长。任何失败仅
// 打印日志，不影响启动器主流程；问题定位后整体移除。
package diag

import (
	"log"
	"net/http"
	_ "net/http/pprof" // 注册 pprof 处理器到 DefaultServeMux
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"bao/internal/ui"
)

// stateLogPath 返回内存日志路径（~/.local/state/bao/mem.log），目录不存在时创建。
func stateLogPath() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	dir = filepath.Join(dir, "bao")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "mem.log"), nil
}

// procKB 读取 /proc/self 中指定 status 字段（kB）或 smaps_rollup 字段（kB）。
func procKB(file, key string) int64 {
	b, err := os.ReadFile("/proc/self/" + file)
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, key+":") {
			v, _ := strconv.ParseInt(strings.Fields(line)[1], 10, 64)
			return v
		}
	}
	return -1
}

// Start 启动周期内存采样与本机 pprof；均以后台 goroutine 运行。
// pprof 仅绑定回环地址（诊断设施，不对外服务）。
func Start() {
	path, err := stateLogPath()
	if err != nil {
		log.Println("诊断日志路径创建失败:", err)
	} else {
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.WriteString("# === 新进程启动 " + time.Now().Format(time.RFC3339) +
				" version=" + buildVersion + " pid=" + strconv.Itoa(os.Getpid()) + " ===\n")
			f.Close()
		}
		go sampleLoop(path)
	}
	srv := &http.Server{Addr: "127.0.0.1:19666", Handler: nil, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			log.Println("pprof 启动失败（不影响使用）:", err)
		}
	}()
}

// sampleLoop 每 30s 追加一行内存采样。
func sampleLoop(path string) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for range t.C {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		line := time.Now().Format(time.RFC3339) +
			" rss=" + strconv.FormatInt(procKB("status", "VmRSS"), 10) + "kB" +
			" anon=" + strconv.FormatInt(procKB("smaps_rollup", "Anonymous"), 10) + "kB" +
			" hwm=" + strconv.FormatInt(procKB("status", "VmHWM"), 10) + "kB" +
			" heap=" + strconv.FormatFloat(float64(m.HeapAlloc)/1e6, 'f', 1, 64) + "MB" +
			" goroutines=" + strconv.Itoa(runtime.NumGoroutine()) +
			" headerAnomalies=" + strconv.FormatInt(ui.DebugHeaderCreates(), 10) + "\n"
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		f.WriteString(line)
		f.Close()
	}
}

// SetVersion 注入版本号（main 在 Start 前调用，写入采样日志的进程头行）。
func SetVersion(v string) { buildVersion = v }

// buildVersion 由 SetVersion 设置，避免 diag 直接依赖 build 包的注入时序。
var buildVersion = "dev"
