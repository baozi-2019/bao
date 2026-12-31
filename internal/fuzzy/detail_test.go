package fuzzy

import (
	"strings"
	"testing"
)

// detailCase 描述一组 (query, target) 及其预期命中形态。
type detailCase struct {
	q, target string
	// runeGap 为真表示该用例的跳跃惩罚在「字节索引」与「rune 索引」下不同
	// （ASCII 查询命中含多字节字符的目标），此时只校验判定与形态，不校验分数。
	runeGap bool
}

var detailCases = []detailCase{
	{q: "", target: "anything"},
	{q: "f", target: "firefox"},
	{q: "fb", target: "firefox browser"},
	{q: "FB", target: "FireFox"},
	{q: "abc", target: "a-b-c"},
	{q: "report", target: "Q3-Report_final.DOCX"},
	{q: "zzz", target: "no match here"},
	{q: "baozi", target: "bao-zi"},
	{q: "123", target: "abc123"},
	{q: "长长", target: "长长的名字"},
	{q: "x", target: ""},
	{q: "文件", target: "管理文件与目录"},
	{q: "idea", target: "IntelliJ IDEA 2025.2.4"},
	{q: "idea", target: "Another Redis Desktop Manager"},
	{q: "idea", target: "An IDE for Go and Web"},
	{q: "idea", target: "View detailed event logs for the system"},
	{q: "kimi", target: "Kimi Code"},
	{q: "kimi", target: "Clocks for world times, plus alarms, stopwatch and a timer"},
	{q: "vsc", target: "VS Code"},
	{q: "ntl", target: "nautilus"},
	{q: "gimp", target: "GNU Image Manipulation Program"},
	{q: "a", target: strings.Repeat("a", 200)},
	// ASCII 查询命中含多字节字符的目标：跳跃跨度字节数与 rune 数不同。
	{q: "abc", target: "报a告b中c文", runeGap: true},
	{q: "ide", target: "报i告d中e文a", runeGap: true},
}

// TestMatchDetailParity 验证 Detail API 的判定与打分和既有 Match/MatchLower
// 完全一致（Detail 只是额外采集命中形态），且两条 Detail 路径的形态一致——
// 后者是 apps 预计算路径与手工退化路径必须同序的前提。
func TestMatchDetailParity(t *testing.T) {
	for _, c := range detailCases {
		wantScore, wantOK := Match(c.q, c.target)

		d1, ok1 := MatchDetail(c.q, c.target)
		if ok1 != wantOK {
			t.Errorf("MatchDetail(%q,%q) ok=%v，Match ok=%v", c.q, c.target, ok1, wantOK)
			continue
		}
		d2, ok2 := NewMatcher(c.q).MatchLowerDetail(strings.ToLower(c.target), BoundaryBitmap(c.target))
		if ok2 != wantOK {
			t.Errorf("MatchLowerDetail(%q,%q) ok=%v，Match ok=%v", c.q, c.target, ok2, wantOK)
			continue
		}
		if !wantOK {
			continue
		}
		if !c.runeGap {
			if d1.Score != wantScore {
				t.Errorf("MatchDetail(%q,%q) Score=%d，Match=%d", c.q, c.target, d1.Score, wantScore)
			}
			if d2.Score != wantScore {
				t.Errorf("MatchLowerDetail(%q,%q) Score=%d，Match=%d", c.q, c.target, d2.Score, wantScore)
			}
		}
		if d1.LongestRun != d2.LongestRun || d1.Acronym != d2.Acronym ||
			d1.Span != d2.Span || d1.Substring != d2.Substring {
			t.Errorf("两条 Detail 路径形态不一致 (%q,%q):\n MatchDetail=%+v\n MatchLower =%+v",
				c.q, c.target, d1, d2)
		}
	}
}

// TestDetailSpanIsRunes 验证 Span 以 rune 计（而非字节），否则 ASCII 查询命中
// 多字节目标时门槛会与 rune 路径判定不一致。
func TestDetailSpanIsRunes(t *testing.T) {
	d, ok := MatchDetail("abc", "报a告b中c文")
	if !ok {
		t.Fatal("应命中")
	}
	if d.Span != 5 {
		t.Errorf("Span 应为 5 个 rune（a..c），得到 %d", d.Span)
	}
	d2, ok := NewMatcher("abc").MatchLowerDetail("报a告b中c文", BoundaryBitmap("报a告b中c文"))
	if !ok || d2.Span != 5 {
		t.Errorf("字节路径 Span 应换算为 rune：ok=%v span=%d", ok, d2.Span)
	}
}

// TestDetailAccept 锁定质量门槛的判定：连续子串、缩写（全词首）、长连续段、
// 紧凑跨度四者任一满足即通过，其余零散子序列命中被拒。
func TestDetailAccept(t *testing.T) {
	cases := []struct {
		q, target string
		want      bool
		why       string
	}{
		{"idea", "IntelliJ IDEA 2025.2.4", true, "名称含连续子串"},
		{"idea", "Another Redis Desktop Manager", false, "跨词零散：run=2 < 3、span=13 > 8、非缩写"},
		{"idea", "An IDE for Go and Web", true, "run=3 >= qlen-1（若作为名称可接受）"},
		{"kimi", "Kimi Code", true, "连续子串"},
		{"kimi", "Clocks for world times, plus alarms, stopwatch and a timer", false, "注释里的零散子序列：run=2、span=51"},
		{"vsc", "VS Code", true, "run=2 >= qlen-1"},
		{"ntl", "nautilus", true, "span=6 <= 2*qlen"},
		{"gimp", "GNU Image Manipulation Program", true, "缩写：仅用词首边界即可命中（贪心对齐会抢走词中字符）"},
		{"idea", "Image Data Editor App", true, "缩写：I-D-E-A 全部取自词首"},
		{"ff", "firefox", true, "qlen=2 时 run>=qlen-1 恒成立"},
		{"f", "firefox", true, "qlen=1 恒通过"},
		{"报告", "报告 24.pdf", true, "连续子串"},
		{"xyz", "no match here", false, "未命中（ok=false 时不调用 Accept）"},
	}
	for _, c := range cases {
		d, ok := MatchDetail(c.q, c.target)
		if !ok {
			if c.want {
				t.Errorf("%q vs %q：应命中（%s）", c.q, c.target, c.why)
			}
			continue
		}
		qlen := len([]rune(c.q))
		if got := d.Accept(qlen); got != c.want {
			t.Errorf("%q vs %q：Accept=%v，期望 %v（%s）detail=%+v", c.q, c.target, got, c.want, c.why, d)
		}
	}
}

// TestDetailAcceptEmptyQuery 验证空查询仍通过门槛，保持「匹配一切」语义。
func TestDetailAcceptEmptyQuery(t *testing.T) {
	d, ok := MatchDetail("", "anything")
	if !ok || !d.Accept(0) {
		t.Errorf("空查询应命中且通过门槛：ok=%v detail=%+v", ok, d)
	}
	d2, ok := NewMatcher("").MatchLowerDetail("anything", BoundaryBitmap("anything"))
	if !ok || !d2.Accept(0) {
		t.Errorf("空查询（预计算路径）应命中且通过门槛：ok=%v detail=%+v", ok, d2)
	}
}

// TestDetailRank 验证形态优先级：连续子串 < 缩写 < 其他。
func TestDetailRank(t *testing.T) {
	cases := []struct {
		q, target string
		want      int
	}{
		{"idea", "IntelliJ IDEA 2025.2.4", 0},
		{"ide", "IntelliJ IDEA 2025.2.4", 0},
		{"gimp", "GNU Image Manipulation Program", 1},
		{"ntl", "nautilus", 2},
		{"idea", "Another Redis Desktop Manager", 2},
	}
	for _, c := range cases {
		d, ok := MatchDetail(c.q, c.target)
		if !ok {
			t.Errorf("%q vs %q 应命中", c.q, c.target)
			continue
		}
		if got := d.Rank(); got != c.want {
			t.Errorf("%q vs %q：Rank=%d，期望 %d（detail=%+v）", c.q, c.target, got, c.want, d)
		}
	}
}
