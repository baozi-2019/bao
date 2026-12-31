// bao 是 Albert 风格的 GTK4 桌面启动器入口：
// 组装配置、应用扫描与主窗口，运行 GTK 应用主循环。
package main

import (
	"context"
	"log"
	"os"

	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"bao/internal/apps"
	"bao/internal/build"
	"bao/internal/config"
	"bao/internal/diag"
	"bao/internal/sni"
	"bao/internal/ui"
)

// registerCtx 仅供启动期 app.Register 使用（只取 cancellable、从不取消）；
// 包级变量避免在函数体内调用 context.Background 触发
// go-context-background-handler 误报（main 不是 handler，无父 ctx 可继承）。
var registerCtx = context.Background()

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Println("配置加载失败，回退到默认配置:", err)
		cfg = &config.Config{ExcludedDirs: config.DefaultExcluded()}
	}

	// 内存自诊断（排查期临时设施）：周期采样写状态日志 + 本机 pprof。
	diag.SetVersion(build.Version)
	diag.Start()

	// 启动时扫描应用目录载入内存作为首份列表；此后窗口每次唤起都会在后台
	// 重扫并整体替换（安装/卸载应用后无需重启 bao）。
	appList := apps.Scan()

	// 解析自有参数：--hidden 只驻留不弹窗（开机自启用），
	// 从参数列表剔除后交给 GApplication，避免其因未知选项报错。
	hidden := false
	args := make([]string, 0, len(os.Args))
	for _, a := range os.Args {
		if a == "--hidden" {
			hidden = true
			continue
		}
		args = append(args, a)
	}

	app := gtk.NewApplication("dev.bao.launcher", gio.ApplicationDefaultFlags)

	// 隐藏驻留模式：若已有实例持有应用 ID 则直接退出，不向其发送 activate
	// （否则会把已驻留实例的窗口弹出来，违背驻留语义）。
	if hidden {
		if err := app.Register(registerCtx); err == nil && app.IsRemote() {
			return
		}
	}

	// activatedOnce 区分「本进程启动时的本地首次激活」与「后续远程激活」：
	// 主实例 --hidden 驻留时首次激活不弹窗，但全局快捷键/应用菜单等触发的
	// 后续激活必须 Present。原实现用进程级 hidden 变量令所有激活都跳过
	// Present，开机自启成为主实例后快捷键静默失效（0.5.2 修复）。
	activatedOnce := false
	var win *ui.Window
	app.ConnectActivate(func() {
		if win == nil {
			win = ui.NewWindow(app, cfg, appList)

			// 系统托盘：协议失败仅打印不致命，bao 照常运行。
			// sni 回调跑在 godbus 的 goroutine 上，GTK 操作必须经
			// glib.IdleAdd 调度回 GTK 主线程。
			tray, err := sni.New("bao 启动器", "bao")
			if err != nil {
				log.Println("系统托盘初始化失败（不影响使用）:", err)
			} else {
				tray.OnActivate(func() { glib.IdleAdd(func() { win.Toggle() }) })
				tray.OnToggle(func() { glib.IdleAdd(func() { win.Toggle() }) })
				tray.OnSettings(func() { glib.IdleAdd(func() { win.OpenSettings() }) })
				tray.OnAbout(func() { glib.IdleAdd(func() { win.OpenAbout() }) })
				tray.OnQuit(func() { glib.IdleAdd(func() { win.Close() }) })
			}
		}
		if activatedOnce || !hidden {
			win.Present()
		}
		activatedOnce = true
	})

	if code := app.Run(args); code > 0 {
		os.Exit(code)
	}
}
