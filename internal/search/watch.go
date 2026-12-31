// Package search 的增量监听：watcher 用 inotify 把文件系统事件批量应用到
// Cache，使新下载/新建的文件无需等待全量重建即可被搜到。
package search

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// watchMask 只订阅「名字集合变化」：内容修改不影响索引，不订阅 IN_MODIFY。
	watchMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
		unix.IN_DELETE_SELF | unix.IN_MOVE_SELF
	// watchDebounce 是事件静默窗口：停手后这么久才应用一批，避免逐事件写索引。
	watchDebounce = 300 * time.Millisecond
	// watchMaxDelay 是持续 churn（如大仓库 checkout）时的最长合并窗口。
	watchMaxDelay = 2 * time.Second
	// watchBufSize 是单次 read 的缓冲区大小（内核每事件 16 字节头 + 文件名）。
	watchBufSize = 64 * 1024
	// inotifyHeader 是 inotify_event 的定长头：wd/mask/cookie/len 各 4 字节。
	inotifyHeader = 16
)

// opKind 标记一批事件里某个路径的最终动作（同一路径多次事件以最后一次为准）。
type opKind uint8

const (
	opAdd    opKind = iota + 1 // 新建或移入
	opRemove                   // 删除或移出
)

type pathOp struct {
	kind  opKind
	isDir bool
}

// inotifyEvent 是解析后的单条事件。
type inotifyEvent struct {
	Wd   int
	Mask uint32
	Name string
}

// Watcher 监听一组目录并把增删改事件批量应用到 Cache。
// 生命周期：NewWatcher → Watch（遍历期逐目录建立监听）→ Start(cache) → Close()。
// 监听失败不会让索引不可用：watch/实例上限耗尽（ENOSPC/EMFILE）标记降级
// （Healthy() 返回 false，调用方退回短保鲜）；文件系统不支持等局部缺口只记入
// Uncovered()，由调用方的兜底全量重建覆盖。
type Watcher struct {
	fd      int
	stopR   int
	stopW   int
	exclude func(name, fullPath string) bool

	mu        sync.Mutex
	wdDir     map[int]string
	dirWd     map[string]int
	cache     *Cache
	closed    bool
	started   bool
	degraded  bool // watch/实例上限耗尽：大面积未覆盖
	stale     bool // 事件队列溢出：丢过事件
	uncovered int  // 未能建立监听的目录数（文件系统不支持等局部缺口）
	done      chan struct{}
}

// NewWatcher 创建 inotify 实例与停止管道；不添加任何监听。
func NewWatcher(exclude func(name, fullPath string) bool) (*Watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &Watcher{
		fd:      fd,
		stopR:   pipe[0],
		stopW:   pipe[1],
		exclude: exclude,
		wdDir:   make(map[int]string),
		dirWd:   make(map[string]int),
		done:    make(chan struct{}),
	}, nil
}

// Watch 为 dir 建立监听（幂等）。
func (w *Watcher) Watch(dir string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if _, ok := w.dirWd[dir]; ok {
		return
	}
	wd, err := unix.InotifyAddWatch(w.fd, dir, watchMask)
	if err != nil {
		switch err {
		case unix.ENOENT:
			// 目录已消失：正常竞态，不降级也不计缺口。
		case unix.ENOSPC, unix.EMFILE:
			w.degraded = true // watch/实例上限耗尽：大面积未覆盖
		default:
			w.uncovered++ // 文件系统不支持（如网络挂载）等局部缺口
		}
		return
	}
	w.wdDir[wd] = dir
	w.dirWd[dir] = wd
}

// Start 绑定索引并启动事件循环（幂等；Close 之后调用无效）。
func (w *Watcher) Start(c *Cache) {
	w.mu.Lock()
	if w.closed || w.started {
		w.mu.Unlock()
		return
	}
	w.cache = c
	w.started = true
	w.mu.Unlock()
	go w.loop()
}

// Healthy 报告监听是否完整可用（未因资源耗尽降级、未发生队列溢出）。
// 局部缺口（Uncovered）不影响健康判定，由兜底重建覆盖。
func (w *Watcher) Healthy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.degraded && !w.stale
}

// Stale 报告是否发生过事件队列溢出（事件已丢失，需要全量重建）。
func (w *Watcher) Stale() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stale
}

// WatchCount 返回已建立的监听数（诊断用）。
func (w *Watcher) WatchCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dirWd)
}

// Uncovered 返回未能建立监听的目录数（文件系统不支持等局部缺口，诊断用）。
func (w *Watcher) Uncovered() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.uncovered
}

// Close 停止事件循环并释放 inotify 实例（幂等）。
func (w *Watcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	started := w.started
	w.mu.Unlock()

	_ = unix.Close(w.stopW) // 唤醒 poll
	if started {
		<-w.done
	}
	_ = unix.Close(w.fd)
	_ = unix.Close(w.stopR)
}

// loop 是事件循环：poll 等事件或去抖超时，事件累积成批后一次性写入索引。
func (w *Watcher) loop() {
	defer close(w.done)

	buf := make([]byte, watchBufSize)
	pfds := []unix.PollFd{
		{Fd: int32(w.fd), Events: unix.POLLIN},
		{Fd: int32(w.stopR), Events: unix.POLLIN},
	}
	ops := make(map[string]pathOp)
	var first, last time.Time

	for {
		timeout := -1
		if len(ops) > 0 {
			deadline := last.Add(watchDebounce)
			if maxDeadline := first.Add(watchMaxDelay); maxDeadline.Before(deadline) {
				deadline = maxDeadline
			}
			if d := time.Until(deadline); d <= 0 {
				w.flush(ops)
				ops = make(map[string]pathOp)
				first, last = time.Time{}, time.Time{}
				continue
			} else {
				timeout = int(d.Milliseconds())
				if timeout < 1 {
					timeout = 1
				}
			}
		}

		n, err := unix.Poll(pfds, timeout)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return
		}
		if pfds[1].Revents != 0 {
			return // 收到停止信号
		}
		if n == 0 {
			continue // 超时：下一轮按 deadline 决定是否 flush
		}
		if pfds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return // inotify 实例异常（fd 已关闭等）：退出循环，避免空转
		}
		if pfds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		nr, err := unix.Read(w.fd, buf)
		if err != nil {
			if err == unix.EINTR || err == unix.EAGAIN {
				continue
			}
			return
		}
		if nr <= 0 {
			continue
		}

		now := time.Now()
		overflow := false
		forEachInotifyEvent(buf[:nr], func(ev inotifyEvent) {
			if ev.Mask&unix.IN_Q_OVERFLOW != 0 {
				overflow = true
				return
			}
			w.handleEvent(ev, ops)
		})
		if overflow {
			// 事件已丢失：丢弃半成品批次，交给调用方全量重建。
			w.mu.Lock()
			w.stale = true
			w.mu.Unlock()
			ops = make(map[string]pathOp)
			first, last = time.Time{}, time.Time{}
			continue
		}
		if len(ops) > 0 {
			if first.IsZero() {
				first = now
			}
			last = now
		}
	}
}

// handleEvent 把单条事件折叠进当前批次（同一路径以最后一次事件为准）。
func (w *Watcher) handleEvent(ev inotifyEvent, ops map[string]pathOp) {
	w.mu.Lock()
	dir, known := w.wdDir[ev.Wd]
	w.mu.Unlock()

	if ev.Mask&unix.IN_IGNORED != 0 { // 内核已移除该监听
		w.mu.Lock()
		if d, ok := w.wdDir[ev.Wd]; ok {
			delete(w.wdDir, ev.Wd)
			delete(w.dirWd, d)
		}
		w.mu.Unlock()
		return
	}
	if !known {
		return
	}
	if ev.Mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0 {
		ops[dir] = pathOp{kind: opRemove, isDir: true}
		w.dropWatchesUnder(dir)
		return
	}
	if ev.Name == "" {
		return
	}
	path := filepath.Join(dir, ev.Name)
	isDir := ev.Mask&unix.IN_ISDIR != 0
	switch {
	case ev.Mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
		ops[path] = pathOp{kind: opAdd, isDir: isDir}
	case ev.Mask&(unix.IN_DELETE|unix.IN_MOVED_FROM) != 0:
		ops[path] = pathOp{kind: opRemove, isDir: isDir}
		if isDir {
			w.dropWatchesUnder(path)
		}
	}
}

// flush 把一批折叠后的操作写入索引：新增目录先建立监听再补扫子树
// （覆盖「事件到达与监听建立之间」的竞态窗口），删除目录按前缀清子树。
func (w *Watcher) flush(ops map[string]pathOp) {
	w.mu.Lock()
	c := w.cache
	w.mu.Unlock()
	if c == nil || len(ops) == 0 {
		return
	}

	var adds []Entry
	var removes, prefixes []string
	for path, op := range ops {
		name := filepath.Base(path)
		if op.kind == opAdd {
			if strings.HasPrefix(name, ".") {
				continue // 隐藏项不入索引
			}
			if op.isDir && w.exclude(name, path) {
				continue // 被排除目录：不入索引、不监听
			}
			if op.isDir {
				// walkEntries 先对根目录回调 onDir（建立监听）再遍历，
				// 移入的目录可能已有内容，需整棵补扫。
				adds = append(adds, walkEntries(context.Background(), path, w.exclude, true, w.Watch)...)
			} else {
				adds = append(adds, newEntry(name, path, false))
			}
			continue
		}
		removes = append(removes, path)
		if op.isDir {
			prefixes = append(prefixes, path)
		}
	}
	c.Apply(adds, removes, prefixes)
}

// dropWatchesUnder 摘除 dir 及其子树的全部监听（内核在目录被删时也会自动移除，
// 这里额外覆盖「目录被移出」的情形）。
func (w *Watcher) dropWatchesUnder(dir string) {
	prefix := dir + string(filepath.Separator)
	w.mu.Lock()
	var wds []int
	for d, wd := range w.dirWd {
		if d == dir || strings.HasPrefix(d, prefix) {
			wds = append(wds, wd)
		}
	}
	for _, wd := range wds {
		if d, ok := w.wdDir[wd]; ok {
			delete(w.wdDir, wd)
			delete(w.dirWd, d)
		}
	}
	w.mu.Unlock()
	for _, wd := range wds {
		_, _ = unix.InotifyRmWatch(w.fd, uint32(wd))
	}
}

// forEachInotifyEvent 解析 read 返回的原始事件流（定长头 + 变长文件名）。
func forEachInotifyEvent(buf []byte, fn func(inotifyEvent)) {
	for off := 0; off+inotifyHeader <= len(buf); {
		wd := int32(binary.NativeEndian.Uint32(buf[off:]))
		mask := binary.NativeEndian.Uint32(buf[off+4:])
		nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
		end := off + inotifyHeader + nameLen
		if end > len(buf) {
			return // 截断的尾部事件直接丢弃
		}
		name := ""
		if nameLen > 0 {
			name = strings.TrimRight(string(buf[off+inotifyHeader:end]), "\x00")
		}
		fn(inotifyEvent{Wd: int(wd), Mask: mask, Name: name})
		off = end
	}
}
