// Package fuzzy 提供大小写不敏感的子序列模糊匹配与打分。
package fuzzy

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Match 报告 query 是否为 target 的子序列（大小写不敏感），并给出打分，越高越优。
// 空 query 视为匹配，得分为 0。
func Match(query, target string) (score int, ok bool) {
	if query == "" {
		return 0, true
	}

	q := []rune(query)
	t := []rune(target)

	qi := 0
	last := -2 // 上一个命中位置（-2 表示尚未命中）
	for ti := 0; ti < len(t) && qi < len(q); ti++ {
		if unicode.ToLower(q[qi]) != unicode.ToLower(t[ti]) {
			continue
		}
		score += 3
		switch {
		case ti == last+1:
			score += 5 // 连续命中
		case last >= -1:
			if gap := ti - last - 1; gap > 0 {
				score -= min(gap, 8) // 跳跃惩罚，封顶避免长名被过度惩罚
			}
		}
		if ti == 0 || isBoundary(t, ti) {
			score += 7 // 词首命中
		}
		last = ti
		qi++
	}
	if qi < len(q) {
		return 0, false
	}
	return score, true
}

// isBoundary 报告 target 位置 i 是否处于词首（前一个字符为分隔符，或驼峰大写转换处）。
func isBoundary(t []rune, i int) bool {
	prev := t[i-1]
	cur := t[i]
	if prev == '/' || prev == '-' || prev == '_' || prev == ' ' || prev == '.' {
		return true
	}
	return unicode.IsLower(prev) && unicode.IsUpper(cur)
}

// Matcher 持有查询的预计算形态（小写 rune 序列 + 字符存在位图 + 纯 ASCII 标记），
// 配合预先小写且带词首边界位图的目标（见 BoundaryBitmap/CharMask），匹配期
// 零分配、无大小写转换；查询含非 ASCII 时自动退化为 rune 级内循环。
type Matcher struct {
	q     []rune
	qstr  string // 小写查询串，供 Detail 的连续子串判定
	mask  uint64
	ascii bool
}

// NewMatcher 预计算查询形态；空查询匹配一切（得 0 分）。
func NewMatcher(query string) Matcher {
	lower := strings.ToLower(query)
	m := Matcher{q: []rune(lower), qstr: lower, ascii: true}
	for _, r := range m.q {
		m.mask |= 1 << (uint(r) & 63)
		if r > unicode.MaxASCII {
			m.ascii = false
		}
	}
	return m
}

// RuneLen 返回查询的 rune 数；目标字节数小于它时绝不可能匹配。
func (m Matcher) RuneLen() int { return len(m.q) }

// Mask 返回查询字符的存在位图，供调用方与目标的 CharMask 做 O(1) 预筛：
// q.Mask() &^ t.Mask != 0 即查询必有字符在目标中缺失，可直接拒绝（无假阴性）。
func (m Matcher) Mask() uint64 { return m.mask }

// MatchLower 在已小写的目标上执行匹配，bound 为目标的词首边界位图。
// 判定与打分语义和 Match 一致（连续命中、跳跃封顶惩罚、词首加分）。
func (m Matcher) MatchLower(lower string, bound uint64) (score int, ok bool) {
	if len(m.q) == 0 {
		return 0, true
	}
	if m.ascii {
		return m.matchASCII(lower, bound)
	}
	return m.matchRunes(lower)
}

// matchASCII 字节级内循环：查询纯 ASCII 时按字节比较与按 rune 比较等价
// （ASCII 字节不会作为 UTF-8 续字节出现）；连续/跳跃/词首都按字节位计。
func (m Matcher) matchASCII(lower string, bound uint64) (score int, ok bool) {
	qi, last := 0, -2
	for ti := 0; ti < len(lower) && qi < len(m.q); ti++ {
		if lower[ti] != byte(m.q[qi]) {
			continue
		}
		score += 3
		switch {
		case ti == last+1:
			score += 5
		case last >= -1:
			score -= min(ti-last-1, 8)
		}
		if ti == 0 || bound&(1<<uint(ti)) != 0 {
			score += 7
		}
		last = ti
		qi++
	}
	if qi < len(m.q) {
		return 0, false
	}
	return score, true
}

// matchRunes rune 级内循环：小写目标丢失了原大小写，驼峰边界不可得，
// 仅分隔符边界与首位给予词首加分（非 ASCII 查询罕见，此退化可接受）。
func (m Matcher) matchRunes(lower string) (score int, ok bool) {
	t := []rune(lower)
	qi, last := 0, -2
	for ti := 0; ti < len(t) && qi < len(m.q); ti++ {
		if t[ti] != m.q[qi] {
			continue
		}
		score += 3
		switch {
		case ti == last+1:
			score += 5
		case last >= -1:
			score -= min(ti-last-1, 8)
		}
		if ti == 0 || isSep(t[ti-1]) {
			score += 7
		}
		last = ti
		qi++
	}
	if qi < len(m.q) {
		return 0, false
	}
	return score, true
}

// isSep 报告 r 是否为词首分隔符（与 isBoundary 的分隔符集合一致）。
func isSep(r rune) bool {
	return r == '/' || r == '-' || r == '_' || r == ' ' || r == '.'
}

// BoundaryBitmap 返回 t 的词首边界位图：bit i 为 1 表示字节 i 处于词首
// （位置 0，或前一字节为分隔符，或为小写转大写的驼峰边界）。
// 超过 64 字节的名字该位恒为 0，仅损失词首加分，不影响判定正确性。
func BoundaryBitmap(t string) uint64 {
	var bm uint64
	for i := 0; i < len(t) && i < 64; i++ {
		if i == 0 || isSepByte(t[i-1]) || (isLowerByte(t[i-1]) && isUpperByte(t[i])) {
			bm |= 1 << uint(i)
		}
	}
	return bm
}

func isSepByte(b byte) bool {
	switch b {
	case '/', '-', '_', ' ', '.':
		return true
	}
	return false
}

func isLowerByte(b byte) bool { return 'a' <= b && b <= 'z' }
func isUpperByte(b byte) bool { return 'A' <= b && b <= 'Z' }

// CharMask 返回 t 中出现过字符的位图（字节值 mod 64）：无假阴性、允许假阳性，
// 适合做「查询字符是否全部可能存在」的 O(1) 预筛。对多字节 UTF-8 依然成立：
// 任一变体的末字节低 6 位恰为该字符码位低 6 位，故查询字符的（码位 mod 64）
// 必被其 UTF-8 末字节的（字节 mod 64）覆盖。
func CharMask(t string) uint64 {
	var m uint64
	for i := 0; i < len(t); i++ {
		m |= 1 << (uint(t[i]) & 63)
	}
	return m
}

// Detail 描述一次子序列对齐的结构信息：Score 与 Match/MatchLower 的打分完全
// 一致，另附命中形态，供调用方做质量门槛（见 Accept）。
type Detail struct {
	// Score 是与 Match/MatchLower 完全一致的得分。
	Score int
	// LongestRun 是最长连续命中段的长度（命中时 >= 1）。
	LongestRun int
	// Acronym 报告 query 能否仅用 target 的词首边界位置依次命中（缩写风格，
	// 如 gimp → GNU Image Manipulation Program）。它独立于贪心对齐：贪心会把
	// 词中字符当作命中（Image 的 m），导致「全词首」在贪心结果里几乎不成立。
	Acronym bool
	// Span 是首次命中到末次命中的跨度（rune 数，含两端）。
	Span int
	// Substring 报告 query 是否为 target 的连续子串（大小写不敏感）。
	Substring bool
}

// Accept 报告一次命中是否达到最低质量门槛；qlen 为查询的 rune 数。
// 任一条件满足即通过：
//  1. 连续子串命中；
//  2. 缩写命中（全部取自词首边界）；
//  3. 最长连续段 >= qlen-1；
//  4. 命中跨度 <= 2*qlen（紧凑跳跃，保留 ntl → nautilus 这类跳元音缩写）。
//
// 门槛只看命中形态、不看分数：贪心最左对齐会让「名称里明明有连续子串」的
// 目标因为前面的干扰字符而低分（IntelliJ IDEA 搜 idea 仅 21 分，低于噪声 20 分），
// 分数阈值无法区分二者。qlen <= 2 时条件 3 恒成立，短查询保持既有子序列语义；
// qlen == 0（空查询）同样通过，保持「空查询匹配一切」的既有语义。
func (d Detail) Accept(qlen int) bool {
	if d.Substring || d.Acronym {
		return true
	}
	if d.LongestRun >= qlen-1 {
		return true
	}
	return d.Span <= 2*qlen
}

// Rank 返回命中形态的优先级（越小越优）：连续子串 0、缩写 1、其余 2。
// 供调用方在通过门槛的命中之间排序：贪心对齐的得分会让「名称里有连续子串」
// 的目标低于「跨词零散凑出来」的目标（IntelliJ IDEA 搜 ide 仅 13 分，
// Another Redis Desktop Manager 19 分），形态优先级先于得分才能把名字对得上的排前面。
func (d Detail) Rank() int {
	switch {
	case d.Substring:
		return 0
	case d.Acronym:
		return 1
	default:
		return 2
	}
}

// MatchDetail 与 Match 的判定与打分完全一致，额外返回命中形态。
func MatchDetail(query, target string) (Detail, bool) {
	if query == "" {
		return Detail{}, true
	}
	q := []rune(strings.ToLower(query))
	t := []rune(target)
	d := Detail{Substring: strings.Contains(strings.ToLower(target), strings.ToLower(query))}
	qi, last, run, maxRun, first := 0, -2, 0, 0, -1
	for ti := 0; ti < len(t) && qi < len(q); ti++ {
		if unicode.ToLower(q[qi]) != unicode.ToLower(t[ti]) {
			continue
		}
		d.Score += 3
		if ti == last+1 {
			d.Score += 5
			run++
		} else {
			if last >= -1 {
				if gap := ti - last - 1; gap > 0 {
					d.Score -= min(gap, 8)
				}
			}
			run = 1
		}
		if ti == 0 || isBoundary(t, ti) {
			d.Score += 7
		}
		if first < 0 {
			first = ti
		}
		last = ti
		qi++
		if run > maxRun {
			maxRun = run
		}
	}
	if qi < len(q) {
		return Detail{}, false
	}
	d.LongestRun = maxRun
	d.Span = last - first + 1
	d.Acronym = acronymRunes(q, t, false)
	return d, true
}

// MatchLowerDetail 在已小写的目标上执行匹配并返回命中形态；判定与打分语义
// 和 MatchLower 完全一致（ASCII 查询走字节级内循环，非 ASCII 退化为 rune 级）。
func (m Matcher) MatchLowerDetail(lower string, bound uint64) (Detail, bool) {
	if len(m.q) == 0 {
		return Detail{}, true
	}
	if m.ascii {
		return m.matchASCIIDetail(lower, bound)
	}
	return m.matchRunesDetail(lower)
}

// matchASCIIDetail 是 matchASCII 的形态采集版：打分逐项一致，另记最长连续段、
// 词首命中与跨度。跨度按 rune 计（目标可能含多字节字符），与 rune 路径同量纲。
func (m Matcher) matchASCIIDetail(lower string, bound uint64) (Detail, bool) {
	d := Detail{Substring: strings.Contains(lower, m.qstr)}
	qi, last, run, maxRun, first := 0, -2, 0, 0, -1
	for ti := 0; ti < len(lower) && qi < len(m.q); ti++ {
		if lower[ti] != byte(m.q[qi]) {
			continue
		}
		d.Score += 3
		if ti == last+1 {
			d.Score += 5
			run++
		} else {
			if last >= -1 {
				if gap := ti - last - 1; gap > 0 {
					d.Score -= min(gap, 8)
				}
			}
			run = 1
		}
		if ti == 0 || bound&(1<<uint(ti)) != 0 {
			d.Score += 7
		}
		if first < 0 {
			first = ti
		}
		last = ti
		qi++
		if run > maxRun {
			maxRun = run
		}
	}
	if qi < len(m.q) {
		return Detail{}, false
	}
	d.LongestRun = maxRun
	d.Span = utf8.RuneCountInString(lower[first : last+1])
	d.Acronym = acronymASCII(m.q, lower, bound)
	return d, true
}

// matchRunesDetail 是 matchRunes 的形态采集版：小写目标丢失了原大小写，
// 驼峰边界不可得，仅分隔符边界与首位给予词首加分（与 matchRunes 一致）。
func (m Matcher) matchRunesDetail(lower string) (Detail, bool) {
	t := []rune(lower)
	d := Detail{Substring: strings.Contains(lower, m.qstr)}
	qi, last, run, maxRun, first := 0, -2, 0, 0, -1
	for ti := 0; ti < len(t) && qi < len(m.q); ti++ {
		if t[ti] != m.q[qi] {
			continue
		}
		d.Score += 3
		if ti == last+1 {
			d.Score += 5
			run++
		} else {
			if last >= -1 {
				if gap := ti - last - 1; gap > 0 {
					d.Score -= min(gap, 8)
				}
			}
			run = 1
		}
		if ti == 0 || isSep(t[ti-1]) {
			d.Score += 7
		}
		if first < 0 {
			first = ti
		}
		last = ti
		qi++
		if run > maxRun {
			maxRun = run
		}
	}
	if qi < len(m.q) {
		return Detail{}, false
	}
	d.LongestRun = maxRun
	d.Span = last - first + 1
	d.Acronym = acronymRunes(m.q, t, true)
	return d, true
}

// acronymRunes 报告 q 能否仅用 t 的词首边界位置依次命中（缩写风格）。
// sepOnly 为真时只认分隔符边界（小写目标已丢失驼峰信息），与 matchRunes 一致。
func acronymRunes(q, t []rune, sepOnly bool) bool {
	qi := 0
	for ti := 0; ti < len(t) && qi < len(q); ti++ {
		if ti != 0 {
			if sepOnly {
				if !isSep(t[ti-1]) {
					continue
				}
			} else if !isBoundary(t, ti) {
				continue
			}
		}
		if unicode.ToLower(t[ti]) != unicode.ToLower(q[qi]) {
			continue
		}
		qi++
	}
	return qi == len(q)
}

// acronymASCII 是 acronymRunes 的字节级版本，边界取自 bound 位图
// （超过 64 字节的名字该位恒为 0，与打分路径的已知限制一致）。
func acronymASCII(q []rune, lower string, bound uint64) bool {
	qi := 0
	for ti := 0; ti < len(lower) && qi < len(q); ti++ {
		if ti != 0 && bound&(1<<uint(ti)) == 0 {
			continue
		}
		if lower[ti] != byte(q[qi]) {
			continue
		}
		qi++
	}
	return qi == len(q)
}
