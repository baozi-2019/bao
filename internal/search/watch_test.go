package search

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// hasPath 报告结果集里是否含指定路径。
func hasPath(results []Result, path string) bool {
	for _, r := range results {
		if r.Path == path {
			return true
		}
	}
	return false
}

// waitFor 轮询 cond 直至为真或超时。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}

// newWatchedCache 建索引并启动增量监听；inotify 不可用时跳过。
func newWatchedCache(t *testing.T, root string, exclude func(name, fullPath string) bool) (*Cache, *Watcher) {
	t.Helper()
	w, err := NewWatcher(exclude)
	if err != nil {
		t.Skipf("inotify 不可用：%v", err)
	}
	entries := BuildWatched(context.Background(), root, exclude, w.Watch)
	c := NewCache(entries, nil)
	w.Start(c)
	t.Cleanup(w.Close)
	if !w.Healthy() {
		t.Skip("监听降级（watch 上限或文件系统不支持），跳过增量测试")
	}
	return c, w
}

func TestApplyRemoveAddAndPrefix(t *testing.T) {
	c := NewCache([]Entry{
		newEntry("a.txt", "/x/a.txt", false),
		newEntry("d", "/x/d", true),
		newEntry("f.txt", "/x/d/f.txt", false),
		newEntry("keep.txt", "/x/keep.txt", false),
	}, nil)

	added, removed := c.Apply(
		[]Entry{newEntry("b.txt", "/x/b.txt", false)},
		[]string{"/x/a.txt"},
		[]string{"/x/d"},
	)
	if added != 1 || removed != 3 {
		t.Fatalf("added=%d removed=%d，期望 1/3（a.txt + d 子树两条）", added, removed)
	}
	if c.Len() != 2 {
		t.Fatalf("索引应剩 2 条，得到 %d", c.Len())
	}
	if got := c.Filter("keep", 10); len(got) != 1 || got[0].Path != "/x/keep.txt" {
		t.Errorf("keep.txt 应保留：%+v", got)
	}
	if got := c.Filter("f.txt", 10); len(got) != 0 {
		t.Errorf("被删子树不应残留：%+v", got)
	}

	// upsert：同路径再加入应替换而非重复。
	added, removed = c.Apply([]Entry{newEntry("b.txt", "/x/b.txt", false)}, nil, nil)
	if added != 1 || removed != 1 || c.Len() != 2 {
		t.Fatalf("upsert 后 added=%d removed=%d len=%d，期望 1/1/2", added, removed, c.Len())
	}
	if got := c.Filter("b.txt", 10); len(got) != 1 {
		t.Errorf("同路径重复加入不应产生重复条目：%+v", got)
	}

	// 批内去重。
	added, _ = c.Apply([]Entry{
		newEntry("c.txt", "/x/c.txt", false),
		newEntry("c.txt", "/x/c.txt", false),
	}, nil, nil)
	if added != 1 || c.Len() != 3 {
		t.Errorf("批内重复应去重：added=%d len=%d", added, c.Len())
	}
}

func TestWatcherIndexesNewFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := newWatchedCache(t, root, excludeNothing)

	target := filepath.Join(root, "brand-new-report.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 3*time.Second, func() bool { return hasPath(c.Filter("brand-new", 10), target) }) {
		t.Fatalf("新建文件应在去抖后进入索引，当前 %+v", c.Filter("report", 10))
	}
}

func TestWatcherRemovesDeletedFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "to-be-deleted.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := newWatchedCache(t, root, excludeNothing)
	if !hasPath(c.Filter("to-be-deleted", 10), target) {
		t.Fatal("初始索引应含该文件")
	}

	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 3*time.Second, func() bool { return !hasPath(c.Filter("to-be-deleted", 10), target) }) {
		t.Fatalf("删除后应从索引移除，当前 %+v", c.Filter("deleted", 10))
	}
}

func TestWatcherHandlesRename(t *testing.T) {
	root := t.TempDir()
	oldPath := filepath.Join(root, "old-name.txt")
	if err := os.WriteFile(oldPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := newWatchedCache(t, root, excludeNothing)

	newPath := filepath.Join(root, "new-name.txt")
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	ok := waitFor(t, 3*time.Second, func() bool {
		return hasPath(c.Filter("new-name", 10), newPath) && !hasPath(c.Filter("old-name", 10), oldPath)
	})
	if !ok {
		t.Fatalf("重命名后旧路径应消失、新路径应出现：old=%+v new=%+v",
			c.Filter("old-name", 10), c.Filter("new-name", 10))
	}
}

// TestWatcherMovedInDirWithContent 覆盖「移入的目录已带内容」：
// 补扫子树后其文件可搜到，且后续在该目录内新建的文件也能收到事件
// （证明新目录的监听已建立）。
func TestWatcherMovedInDirWithContent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	src := filepath.Join(outside, "moved")
	if err := os.MkdirAll(filepath.Join(src, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "deep", "inside.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := newWatchedCache(t, root, excludeNothing)

	dst := filepath.Join(root, "moved")
	if err := os.Rename(src, dst); err != nil {
		t.Skipf("跨临时目录重命名失败：%v", err)
	}
	inside := filepath.Join(dst, "deep", "inside.txt")
	if !waitFor(t, 3*time.Second, func() bool { return hasPath(c.Filter("inside", 10), inside) }) {
		t.Fatalf("移入目录的既有内容应被补扫进索引：%+v", c.Filter("inside", 10))
	}

	after := filepath.Join(dst, "deep", "after-move.txt")
	if err := os.WriteFile(after, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 3*time.Second, func() bool { return hasPath(c.Filter("after-move", 10), after) }) {
		t.Fatalf("移入目录内新建的文件应可搜到（新目录监听未建立？）：%+v", c.Filter("after-move", 10))
	}
}

// TestWatcherSkipsHiddenAndExcluded 验证增量路径与全量构建同规则：
// 隐藏项与被排除目录不入索引，被排除目录内的新文件同样不入。
func TestWatcherSkipsHiddenAndExcluded(t *testing.T) {
	root := t.TempDir()
	c, _ := newWatchedCache(t, root, excludeNodeModules)

	visible := filepath.Join(root, "visible.txt")
	hidden := filepath.Join(root, ".secret.txt")
	excludedDir := filepath.Join(root, "node_modules")
	if err := os.MkdirAll(excludedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{visible, hidden, filepath.Join(excludedDir, "pkg.js")} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !waitFor(t, 3*time.Second, func() bool { return hasPath(c.Filter("visible", 10), visible) }) {
		t.Fatal("可见文件应进入索引（正向对照）")
	}
	// 正向对照已到达，说明这批事件已被应用；此时隐藏/排除项必须仍不在索引里。
	if got := c.Filter("secret", 10); len(got) != 0 {
		t.Errorf("隐藏项不应入索引：%+v", got)
	}
	if got := c.Filter("pkg", 10); len(got) != 0 {
		t.Errorf("被排除目录内的文件不应入索引：%+v", got)
	}
	// 被排除目录内后续新建的文件同样不应入索引。
	later := filepath.Join(excludedDir, "later.js")
	if err := os.WriteFile(later, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * watchDebounce)
	if got := c.Filter("later", 10); len(got) != 0 {
		t.Errorf("被排除目录内后续新建的文件不应入索引：%+v", got)
	}
}

// TestWatcherCloseStopsUpdates 验证 Close 后不再应用事件（幂等且不泄漏监听）。
func TestWatcherCloseStopsUpdates(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(excludeNothing)
	if err != nil {
		t.Skipf("inotify 不可用：%v", err)
	}
	entries := BuildWatched(context.Background(), root, excludeNothing, w.Watch)
	c := NewCache(entries, nil)
	w.Start(c)
	w.Close()
	w.Close() // 幂等

	target := filepath.Join(root, "after-close.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * watchDebounce)
	if got := c.Filter("after-close", 10); len(got) != 0 {
		t.Errorf("Close 后不应再应用事件：%+v", got)
	}
}

// TestWatchMissingDirKeepsHealthy 验证目录已消失（ENOENT 竞态）不会被误判为降级。
func TestWatchMissingDirKeepsHealthy(t *testing.T) {
	w, err := NewWatcher(excludeNothing)
	if err != nil {
		t.Skipf("inotify 不可用：%v", err)
	}
	defer w.Close()
	w.Watch(filepath.Join(t.TempDir(), "does-not-exist"))
	if !w.Healthy() {
		t.Error("目录不存在属于正常竞态，不应标记降级")
	}
	if w.Stale() {
		t.Error("未启动事件循环不应标记 stale")
	}
}
