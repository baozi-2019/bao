package apps

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// noiseFixture 复刻真实环境里搜 "idea" / "kimi" 时的候选集：名称不含查询词、
// 仅描述里零散出现子序列的应用（GoLand/Logs/Typora…）与真正该命中的应用。
func noiseFixture(t *testing.T) (scanned, manual []App) {
	t.Helper()
	user, _ := xdgEnv(t)
	files := map[string]string{
		"goland.desktop": "Name=GoLand 2025.2.6.4\nComment=An IDE for Go and Web\n",
		"datagrip.desktop": "Name=DataGrip 2025.2.6.2\n" +
			"Comment=The IDE for databases and SQL\n",
		"idea.desktop": "Name=IntelliJ IDEA 2025.2.6.4\n" +
			"Comment=The IDE for pro Java and Kotlin development\n",
		"logs.desktop":    "Name=Logs\nComment=View detailed event logs for the system\n",
		"redis.desktop":   "Name=Another Redis Desktop Manager\nComment=A faster, better and more stable redis desktop manager.\n",
		"image.desktop":   "Name=Image Viewer\nComment=View and edit images\n",
		"typora.desktop":  "Name=Typora\nComment=a minimal Markdown reading & writing app. Change Log: (https://typora.io/releases/all)\n",
		"disks.desktop":   "Name=Disks\nComment=Manage Drives and Media\n",
		"clocks.desktop":  "Name=Clocks\nComment=Clocks for world times, plus alarms, stopwatch and a timer\n",
		"kimi.desktop":    "Name=Kimi Code\nComment=Kimi Code Desktop - Everything you love about Kimi Code, now on desktop\n",
		"browser.desktop": "Name=Firefox\nComment=Web Browser\n",
	}
	for name, body := range files {
		writeDesktop(t, user+"/"+name, "[Desktop Entry]\nType=Application\n"+body)
	}
	scanned = Scan()
	manual = make([]App, len(scanned))
	for i, a := range scanned {
		manual[i] = App{Name: a.Name, Comment: a.Comment, ID: a.ID, NoDisplay: a.NoDisplay}
	}
	return scanned, manual
}

func names(list []App) []string {
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = a.Name
	}
	return out
}

// TestSearchDropsScatteredNoise 锁定用户报告的现象：搜 idea 只应留下名称里
// 真有 idea 的应用，GoLand/Logs/Typora/Another Redis 等靠描述零散子序列
// 挤进来的噪声全部消失；搜 kimi 同理不再出现 Clocks。
func TestSearchDropsScatteredNoise(t *testing.T) {
	scanned, manual := noiseFixture(t)
	for _, q := range []string{"idea", "kimi"} {
		got := names(Search(scanned, q, 20))
		want := names(Search(manual, q, 20))
		if !slices.Equal(got, want) {
			t.Errorf("query %q：预计算路径与退化路径不一致:\n got %v\nwant %v", q, got, want)
		}
		if len(got) != 1 {
			t.Fatalf("query %q：期望恰好 1 个结果，得到 %v", q, got)
		}
	}
	if got := names(Search(scanned, "idea", 20)); got[0] != "IntelliJ IDEA 2025.2.6.4" {
		t.Errorf("idea 应只命中 IntelliJ IDEA，得到 %v", got)
	}
	if got := names(Search(scanned, "kimi", 20)); got[0] != "Kimi Code" {
		t.Errorf("kimi 应只命中 Kimi Code，得到 %v", got)
	}
}

// TestSearchCommentNeedsSubstring 验证描述字段只认连续子串：
// 描述里零散出现查询字母不算命中，描述含连续子串才进注释层。
func TestSearchCommentNeedsSubstring(t *testing.T) {
	scanned, _ := noiseFixture(t)
	// "browser"：Firefox 名称无 browser，描述 "Web Browser" 含连续子串 → 注释层命中。
	got := names(Search(scanned, "browser", 20))
	if !slices.Contains(got, "Firefox") {
		t.Errorf("描述含连续子串应命中注释层，得到 %v", got)
	}
	// "ide"：多个应用的描述含 "IDE" 连续子串 → 注释层命中；
	// 但名称不含 ide 的应用不得因为零散子序列而排到名称命中之前。
	got = names(Search(scanned, "ide", 20))
	if len(got) == 0 {
		t.Fatal("ide 应命中描述含 IDE 的应用")
	}
	if got[0] != "IntelliJ IDEA 2025.2.6.4" {
		t.Errorf("名称命中应排在注释命中之前，首项得到 %q（全部 %v）", got[0], got)
	}
}

// TestSearchNameGateRejectsWideSpread 验证名称字段的跨度门槛：
// "Another Redis Desktop Manager" 的 i-d-e-a 跨 13 个字符，既非子串也非缩写，
// 最长连续段仅 2，应被拒。
func TestSearchNameGateRejectsWideSpread(t *testing.T) {
	scanned, _ := noiseFixture(t)
	for _, a := range Search(scanned, "idea", 20) {
		if strings.Contains(a.Name, "Redis") {
			t.Errorf("跨词零散的名称命中应被拒：%q", a.Name)
		}
	}
}

// TestSearchKeepsLooseShortQueries 验证短查询与缩写查询不被误伤：
// qlen<=2 保持既有子序列语义，缩写（全词首）仍可命中。
func TestSearchKeepsLooseShortQueries(t *testing.T) {
	user, _ := xdgEnv(t)
	writeDesktop(t, user+"/vscode.desktop", "[Desktop Entry]\nType=Application\nName=VS Code\nComment=Code Editing\n")
	writeDesktop(t, user+"/nautilus.desktop", "[Desktop Entry]\nType=Application\nName=Nautilus\nComment=File Manager\n")
	writeDesktop(t, user+"/gimp.desktop", "[Desktop Entry]\nType=Application\nName=GNU Image Manipulation Program\nComment=Image Editor\n")
	list := Scan()

	if got := names(Search(list, "vsc", 10)); !slices.Contains(got, "VS Code") {
		t.Errorf("vsc 应命中 VS Code（run>=qlen-1），得到 %v", got)
	}
	if got := names(Search(list, "ntl", 10)); !slices.Contains(got, "Nautilus") {
		t.Errorf("ntl 应命中 Nautilus（跨度紧凑），得到 %v", got)
	}
	if got := names(Search(list, "gimp", 10)); !slices.Contains(got, "GNU Image Manipulation Program") {
		t.Errorf("gimp 应命中 GNU Image Manipulation Program（缩写），得到 %v", got)
	}
	if got := names(Search(list, "na", 10)); !slices.Contains(got, "Nautilus") {
		t.Errorf("两字查询应保持既有子序列语义，得到 %v", got)
	}
}

// TestSearchRealEnvironment 对真实 XDG 应用目录做回归（默认跳过）：
// 断言用户报告的噪声应用不再出现，且名称含查询词的应用排在最前。
func TestSearchRealEnvironment(t *testing.T) {
	if os.Getenv("BAO_REAL") != "1" {
		t.Skip("设置 BAO_REAL=1 以对真实 XDG 应用目录做回归")
	}
	list := Scan()
	if len(list) == 0 {
		t.Skip("未扫描到任何应用")
	}
	noise := []string{"GoLand", "DataGrip", "Logs", "Another Redis Desktop Manager",
		"Image Viewer", "Typora", "Disks", "Clocks"}
	for _, q := range []string{"idea", "kimi"} {
		got := Search(list, q, 20)
		for _, a := range got {
			for _, n := range noise {
				if strings.HasPrefix(a.Name, n) {
					t.Errorf("query %q：噪声应用 %q 不应出现（comment=%q）", q, a.Name, a.Comment)
				}
			}
		}
		var expect string
		for _, a := range list {
			if strings.Contains(strings.ToLower(a.Name), q) {
				expect = a.Name
				break
			}
		}
		if expect != "" {
			if len(got) == 0 || !strings.Contains(strings.ToLower(got[0].Name), q) {
				t.Errorf("query %q：名称含查询词的应用 %q 应排最前，得到 %v", q, expect, names(got))
			}
		}
	}
}
