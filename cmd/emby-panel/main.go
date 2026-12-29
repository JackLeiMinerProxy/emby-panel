// Emby 用户自助管理面板 —— 服务入口（零配置一键启动）。
//
// 启动流程：
//  1. 读取 LISTEN_ADDR / DATA_DIR（其余环境变量全部是可选覆盖，无必填项）；
//  2. 加载主密钥：PANEL_MASTER_KEY 环境变量 > $DATA_DIR/master.key > 随机生成
//     48 位 A-Za-z0-9 密钥写入 master.key（0600），并在 stdout 单独一行打印一次
//     「PANEL_MASTER_KEY=<48位>」；重启读取文件，不再打印；
//  3. 启动内嵌 PostgreSQL（数据 $DATA_DIR/pg，固定端口 5432，等待 ready），
//     幂等执行内嵌建表脚本；显式设置 PGHOST 时改用外部 PostgreSQL（调试覆盖）；
//  4. 启动时不创建任何管理员账号：管理员表为空时全站重定向 /setup，
//     由浏览器引导创建首位管理员（bcrypt 存储），创建后 /setup 返回 404；
//  5. 启动定时任务（到期检测 + 每月 1 号重置求片计数）与 HTTP 服务；
//     收到 SIGINT/SIGTERM：先停 HTTP → 关连接池 → 优雅停内嵌 PG → 退出。
//
// Emby/TMDB/Webhook 等业务参数登录后在后台「系统配置」页编辑，全部存数据库；
// 未配置时程序正常启动，只有实际调用对应 API 时才提示「未配置」。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"embypanel/internal/config"
	"embypanel/internal/crypto"
	"embypanel/internal/db"
	"embypanel/internal/models"
	"embypanel/internal/server"
	"embypanel/internal/session"
	"embypanel/internal/store"
	"embypanel/web"
)

func main() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[emby-panel] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	// ---- 主密钥：仅首次生成时打印，单独一行、无日志前缀、前后不混入其他输出 ----
	if cfg.MasterKeyGenerated {
		fmt.Printf("PANEL_MASTER_KEY=%s\n", cfg.MasterKey)
		log.Println("请完整复制本行并保存，重启后不再打印。")
		log.Printf("主密钥已写入 %s/master.key（权限 600），请离线备份；丢失后存量加密密码无法解密。", cfg.DataDir)
		log.Println("提示：systemd/journald 会持久保存标准输出，保存密钥后建议清理日志（journalctl --rotate && journalctl --vacuum-time=1s）。")
	}
	if cfg.MasterKeyLegacy {
		log.Println("警告：正在使用旧版 26 位字母主密钥（兼容模式，存量密文仍可解密）。建议备份后轮换为 48 位新密钥。")
	}
	if !cfg.SecureCookie {
		log.Println("提示：SECURE_COOKIE 默认 false（HTTP 部署）。若经 HTTPS 反向代理对外服务，建议设置 SECURE_COOKIE=true。")
	}

	// PostgreSQL 硬性拒绝以 root 运行 initdb/postgres：提前给出清晰指引（仅 Linux）。
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		log.Fatal("内嵌 PostgreSQL 不允许以 root 运行。请创建普通用户（如 useradd -m embypanel）后以该用户启动面板；或显式设置 PGHOST 使用外部数据库。")
	}

	// 先探测监听端口：避免内嵌 PG 启动后才发现 HTTP 端口被占用而留下孤儿数据库进程。
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", cfg.ListenAddr, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ---- 数据库：默认内嵌 PostgreSQL；显式提供 PGHOST 时走外部库（调试覆盖）----
	var embedded *db.Embedded
	if !cfg.PGExternal {
		log.Println("正在启动内嵌 PostgreSQL（首次启动需下载二进制并初始化，请稍候）…")
		embedded, err = db.StartEmbedded(cfg)
		if err != nil {
			log.Fatalf("内嵌数据库启动失败: %v", err)
		}
	} else {
		log.Println("检测到 PGHOST，使用外部 PostgreSQL（调试覆盖模式）")
	}

	st, err := store.New(ctx, cfg)
	if err != nil {
		if embedded != nil {
			_ = embedded.Stop()
		}
		log.Fatalf("数据库初始化失败: %v", err)
	}
	if err := st.InitSchema(ctx, cfg.SchemaFile); err != nil {
		st.Close()
		if embedded != nil {
			_ = embedded.Stop()
		}
		log.Fatalf("建表失败: %v", err)
	}

	// H1：主密钥首次生成记入审计（密钥本身绝不入库、绝不再次打印）。
	if cfg.MasterKeyGenerated {
		st.Audit(ctx, models.AuditLog{
			ActorType:  "system",
			Action:     "master_key_generated",
			TargetType: "system",
			Detail:     "首次启动生成 48 位主密钥，已写入 DATA_DIR/master.key（0600）并一次性打印",
		})
	}

	bc, err := st.LoadBizConfig(ctx)
	if err != nil {
		st.Close()
		if embedded != nil {
			_ = embedded.Stop()
		}
		log.Fatalf("读取系统配置失败: %v", err)
	}
	sessions := session.NewStore(time.Duration(bc.SessionTTLHours) * time.Hour)
	limiter := server.NewRateLimiter(bc.RateLimitPerMinute)
	cipher := crypto.NewCipher(cfg.MasterKey)

	app := server.NewApp(cfg, st, cipher, sessions, limiter)
	if err := app.LoadTemplates(web.FS); err != nil {
		st.Close()
		if embedded != nil {
			_ = embedded.Stop()
		}
		log.Fatalf("模板解析失败: %v", err)
	}
	// 初始化状态判定：管理员表为空 → 全站重定向 /setup（启动时不创建任何管理员）。
	if err := app.InitSetupState(ctx); err != nil {
		st.Close()
		if embedded != nil {
			_ = embedded.Stop()
		}
		log.Fatalf("读取初始化状态失败: %v", err)
	}
	if !app.SetupDone() {
		log.Println("尚未创建管理员：浏览器访问服务地址将自动进入 /setup 引导页创建首位管理员")
	}
	app.StartScheduler(ctx)

	srv := &http.Server{
		Addr:              cfg.ListenAddr, // 由 LISTEN_ADDR 传入，不硬编码端口
		Handler:           app.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Serve(ln) }()
	log.Printf("服务启动，监听 %s", cfg.ListenAddr)

	select {
	case <-ctx.Done():
		log.Println("收到退出信号，优雅关闭…")
	case err := <-srvErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP 服务异常: %v", err)
		}
	}

	// 退出顺序（硬性要求）：先停 HTTP → 关连接池 → 优雅停内嵌 PG。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	st.Close()
	if embedded != nil {
		if err := embedded.Stop(); err != nil {
			log.Printf("内嵌数据库停止异常: %v", err)
		}
	}
	log.Println("已退出")
}
