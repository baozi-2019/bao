// Package search 提供基于模糊匹配的文件系统遍历搜索。
package search

import (
	"cmp"
	"container/heap"
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bao/internal/fuzzy"
)

// Entry 是文件索引中的一条记录：Name/Path/IsDir 对外，lower/bound/chars 为构建期
// 预计算字段，查询期只读，使每次击键的过滤成为零分配、无大小写转换的纯扫描。
type Entry struct {
	Name  string // 原始基名
	Path  string // 完整路径
	IsDir bool   // 是否为目录（watcher 据此建立监听、增量补扫）
	lower string // 小写基名
	bound uint64 // 词首边界位图（fuzzy.BoundaryBitmap）
	chars uint64 // 字符存在位图（fuzzy.CharMask(lower)）
}

// Cache 是 $HOME 可见条目的全量内存索引：窗口唤起时后台构建，排除配置变更或
// 缓存超时后由调用方触发重建，watcher 就绪后由 inotify 事件增量维护。
// 全量索引使任意查询（含删改中间字符等非单调编辑）都能在内存中直接过滤，
// 不再受遍历顺序影响。
type Cache struct {
	mu       sync.RWMutex // Filter 读锁、Apply 写锁
	entries  []Entry
	excluded []string // 构建时的排除配置快照（AllExcluded 的副本）
	builtAt  time.Time
}

// NewCache 由构建好的条目与排除配置快照组装 Cache。
func NewCache(entries []Entry, excluded []string) *Cache {
	return &Cache{entries: entries, excluded: excluded, builtAt: time.Now()}
}

// BuiltAt 返回构建完成时刻；Age 返回距今时长，供超时判定。
func (c *Cache) BuiltAt() time.Time { return c.builtAt }

// Age 返回距构建完成时长。
func (c *Cache) Age() time.Duration { return time.Since(c.builtAt) }

// MatchesConfig 报告缓存的排除快照与当前配置（AllExcluded 列表）是否一致；
// 两侧均为「默认在前、新增在后」的确定性顺序，逐项比较即可。
func (c *Cache) MatchesConfig(excluded []string) bool {
	if len(c.excluded) != len(excluded) {
		return false
	}
	for i := range c.excluded {
		if c.excluded[i] != excluded[i] {
			return false
		}
	}
	return true
}

// Len 返回当前索引条目数（测试与诊断用）。
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// newEntry 构造一条带预计算字段的索引条目。
func newEntry(name, path string, isDir bool) Entry {
	lower := strings.ToLower(name)
	return Entry{
		Name:  name,
		Path:  path,
		IsDir: isDir,
		lower: lower,
		bound: fuzzy.BoundaryBitmap(name),
		chars: fuzzy.CharMask(lower),
	}
}

// walkEntries 按索引规则遍历 root 并收集条目：跳过隐藏项（. 开头）与 exclude 命中的
// 目录，文件与目录都收录。withRoot 决定 root 自身是否作为条目收录（Build 不收录；
// watcher 补扫移入的子树时收录，调用方已确认 root 本身不在隐藏/排除规则内）。
// onDir 非 nil 时在进入每个目录前回调，供 watcher 建立监听——先监听后遍历，
// 遍历期间产生的新增事件不会丢。
// 遍历任一错误（如无权限）跳过不中断；ctx 取消时返回已收集部分。
func walkEntries(ctx context.Context, root string, exclude func(name, fullPath string) bool, withRoot bool, onDir func(dir string)) []Entry {
	var entries []Entry
	isRoot := true
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 无权限等错误：跳过该项，不中断遍历
		}
		if isRoot {
			isRoot = false
			if d.IsDir() && onDir != nil {
				onDir(path) // 根目录本身也要监听：事件可能直接发生在根目录
			}
			if !withRoot {
				return nil // root 本身只作为遍历起点
			}
			entries = append(entries, newEntry(d.Name(), path, d.IsDir()))
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err // ctx 取消：中止遍历，返回已收集结果
		}

		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() && exclude(name, path) {
			return filepath.SkipDir
		}
		if d.IsDir() && onDir != nil {
			onDir(path)
		}
		entries = append(entries, newEntry(name, path, d.IsDir()))
		return nil
	})
	return entries
}

// Build 以与 Files 相同的规则遍历 root（root 自身不参与；跳过隐藏项与 exclude
// 命中的目录；文件与目录都收录），并为每个条目预计算小写名、边界位图与字符位图。
// 遍历任一错误（如无权限）跳过不中断；ctx 取消时返回已收集部分。
func Build(ctx context.Context, root string, exclude func(name, fullPath string) bool) []Entry {
	return walkEntries(ctx, root, exclude, false, nil)
}

// BuildWatched 与 Build 规则完全一致，额外在进入每个目录前回调 onDir
// （供 watcher 建立 inotify 监听）：先监听后遍历，遍历期间的新增事件不会丢，
// 也就不需要构建完成后再补一次全量扫描。
func BuildWatched(ctx context.Context, root string, exclude func(name, fullPath string) bool, onDir func(dir string)) []Entry {
	return walkEntries(ctx, root, exclude, false, onDir)
}

// Filter 在索引上做预筛（长度 + 字符存在位图）与模糊匹配，命中项需通过
// fuzzy.Detail.Accept 质量门槛，再按 形态/得分/名字/路径 排序后截取至多 limit 个。
// 与 Files 的「遍历序前 limit 个」不同，这里是全局最优的前 limit 个：命中数超过
// limit 后用容量为 limit 的小顶堆保留最优者，避免对全部命中做 O(M log M) 排序，
// 总代价 O(M log limit)。query 为空或 limit <= 0 时返回 nil。
func (c *Cache) Filter(query string, limit int) []Result {
	if limit <= 0 || query == "" {
		return nil
	}
	m := fuzzy.NewMatcher(query)
	qlen := m.RuneLen()
	qmask := m.Mask()
	c.mu.RLock()
	defer c.mu.RUnlock()
	h := make(resultHeap, 0, limit)
	for i := range c.entries {
		e := &c.entries[i]
		if len(e.lower) < qlen || qmask&^e.chars != 0 {
			continue
		}
		if d, ok := m.MatchLowerDetail(e.lower, e.bound); ok && d.Accept(qlen) {
			r := Result{Path: e.Path, Name: e.Name, Score: d.Score, shape: uint8(d.Rank())}
			switch {
			case len(h) < limit:
				heap.Push(&h, r)
			case compareResult(r, h[0]) < 0: // 优于当前堆顶（最差保留者）才替换
				h[0] = r
				heap.Fix(&h, 0)
			}
		}
	}
	results := []Result(h)
	slices.SortFunc(results, compareResult)
	return results
}

// Apply 在写锁内一次性应用一批增量：移除 removes 中的精确路径与 prefixes 下整棵
// 子树，并把 adds 追加进索引。新增路径同时进移除集合，实现 upsert——单次 O(n)
// 原地压缩即可完成「替换」，不需要常驻 path→index 映射（25 万条规模的额外内存）。
// 返回实际新增与移除的条目数。
func (c *Cache) Apply(adds []Entry, removes, prefixes []string) (added, removed int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	drop := make(map[string]struct{}, len(removes)+len(adds))
	for _, p := range removes {
		drop[p] = struct{}{}
	}
	for i := range adds {
		drop[adds[i].Path] = struct{}{}
	}
	var sub map[string]struct{}
	if len(prefixes) > 0 {
		sub = make(map[string]struct{}, len(prefixes))
		for _, p := range prefixes {
			sub[p] = struct{}{}
		}
	}
	if len(drop) > 0 || sub != nil {
		kept := c.entries[:0] // 原地压缩复用底层数组，不产生双份索引
		for i := range c.entries {
			e := c.entries[i]
			if _, gone := drop[e.Path]; gone {
				removed++
				continue
			}
			if sub != nil {
				// prefixes 语义为「该目录及其整棵子树」。
				if _, gone := sub[e.Path]; gone {
					removed++
					continue
				}
				if underAnyDir(e.Path, sub) {
					removed++
					continue
				}
			}
			kept = append(kept, e)
		}
		c.entries = kept
	}
	seen := make(map[string]struct{}, len(adds))
	for _, e := range adds {
		if e.Path == "" {
			continue
		}
		if _, dup := seen[e.Path]; dup {
			continue
		}
		seen[e.Path] = struct{}{}
		c.entries = append(c.entries, e)
		added++
	}
	return added, removed
}

// underAnyDir 报告 path 是否位于 dirs 中任一目录之下（不含目录自身）。
func underAnyDir(path string, dirs map[string]struct{}) bool {
	dir := filepath.Dir(path)
	for {
		if _, ok := dirs[dir]; ok {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// sortResults 按形态优先级、得分降序、名字升序、路径升序排序（与 Files 的排序规则一致）。
func sortResults(results []Result) {
	slices.SortFunc(results, compareResult)
}

// compareResult 实现结果排序规则：形态优先级（连续子串 > 缩写 > 其他）升序、
// 得分降序、名字升序、路径升序。形态优先于得分：贪心对齐会让「名字里有连续子串」
// 的目标低于「跨词零散凑出来」的目标。路径唯一，该比较构成全序，因此堆选择的
// top-limit 集合与全量排序后截断一致。
func compareResult(a, b Result) int {
	if c := cmp.Compare(a.shape, b.shape); c != 0 {
		return c
	}
	if c := cmp.Compare(b.Score, a.Score); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	return cmp.Compare(a.Path, b.Path)
}

// resultHeap 是容量上限为 limit 的小顶堆：堆顶为堆内按 compareResult 最差的一条，
// 新命中优于堆顶时替换之，使 Filter 只需保留而非排序全部命中。
type resultHeap []Result

func (h resultHeap) Len() int           { return len(h) }
func (h resultHeap) Less(i, j int) bool { return compareResult(h[i], h[j]) > 0 }
func (h resultHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *resultHeap) Push(x any)        { *h = append(*h, x.(Result)) }
func (h *resultHeap) Pop() any {
	old := *h
	n := len(old) - 1
	r := old[n]
	*h = old[:n]
	return r
}
