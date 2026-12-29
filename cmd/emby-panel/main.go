// Emby 用户自助管理面板 —— 服务入口。
//
// 启动流程：
//  1. 读取环境变量配置（LISTEN_ADDR / PG* / EMBY_* / TMDB_API_KEY / PANEL_MASTER_KEY）；
//  2. 主密钥缺失 → 随机生成 26 位英文字母密钥，仅一次性打印到标准输出日志，
//     程序不入库、不落盘；管理员必须立即保存并通过 PANEL_MASTER_KEY 环境变量注入，
//     否则下次重启会生成新密钥，存量 encrypted_password 将无法解密；
//  3. 连接 PostgreSQL（内置连接池），幂等执行建表脚本；
//  4. 首次启动创建初始管理员（密码一次性打印，登录后请立即修改）；
//  5. 启动定时任务（到期检测 + 每月 1 号重置求片计数）与 HTTP 服务。
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"embypanel/internal/config"
	"embypanel/internal/crypto"
	"embypanel/internal/server"
	"embypanel/internal/session"
	"embypanel/internal/store"
	"embypanel/web"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[emby-panel] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	// ---- 主密钥：一次性打印，绝不持久保存 ----
	if cfg.MasterKeyGenerated {
		log.Println("==================== 主密钥初始化（仅本次打印） ====================")
		log.Printf("PANEL_MASTER_KEY=%s", cfg.MasterKey)
		log.Println("请立即保存该 26 位主密钥，并写入服务环境变量 PANEL_MASTER_KEY。")
		log.Println("程序不存储该密钥；丢失后存量加密密码（encrypted_password）无法解密。")
		log.Println("未配置环境变量时，每次重启都会生成新密钥，旧密文将不可解密！")
		log.Println("====================================================================")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.New(ctx, cfg)
	if err != nil {
		log.Fatalf("数据库初始化失败: %v", err)
	}
	defer st.Close()
	if err := st.InitSchema(ctx, cfg.SchemaFile); err != nil {
		log.Fatalf("建表失败: %v", err)
	}

	// ---- 初始管理员（仅首次）----
	bootstrapAdmin(ctx, st)

	bc, err := st.LoadBizConfig(ctx)
	if err != nil {
		log.Fatalf("读取系统配置失败: %v", err)
	}
	sessions := session.NewStore(time.Duration(bc.SessionTTLHours) * time.Hour)
	limiter := server.NewRateLimiter(bc.RateLimitPerMinute)
	cipher := crypto.NewCipher(cfg.MasterKey)

	app := server.NewApp(cfg, st, cipher, sessions, limiter)
	if err := app.LoadTemplates(web.FS); err != nil {
		log.Fatalf("模板解析失败: %v", err)
	}
	app.StartScheduler(ctx)

	srv := &http.Server{
		Addr:              cfg.ListenAddr, // 由 LISTEN_ADDR 环境变量传入，不硬编码端口
		Handler:           app.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		log.Printf("服务启动，监听 %s", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务失败: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("收到退出信号，优雅关闭…")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// bootstrapAdmin 首次启动创建初始管理员。
// 用户名/密码可用 BOOTSTRAP_ADMIN_USERNAME / BOOTSTRAP_ADMIN_PASSWORD 指定；
// 未指定密码时随机生成并一次性打印到标准输出。
func bootstrapAdmin(ctx context.Context, st *store.Store) {
	username := strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_USERNAME"))
	if username == "" {
		username = "admin"
	}
	password := os.Getenv("BOOTSTRAP_ADMIN_PASSWORD")
	generated := false
	if password == "" {
		p, err := randomPassword(16)
		if err != nil {
			log.Fatalf("生成初始管理员密码失败: %v", err)
		}
		password = p
		generated = true
	}
	hash, err := crypto.HashPassword(password)
	if err != nil {
		log.Fatalf("初始管理员密码哈希失败: %v", err)
	}
	created, err := st.EnsureBootstrapAdmin(ctx, username, hash)
	if err != nil {
		log.Fatalf("初始管理员创建失败: %v", err)
	}
	if created {
		log.Println("==================== 初始管理员（仅本次打印） ====================")
		log.Printf("管理员用户名: %s", username)
		if generated {
			log.Printf("管理员初始密码: %s", password)
		} else {
			log.Println("管理员初始密码: 已通过 BOOTSTRAP_ADMIN_PASSWORD 指定")
		}
		log.Println("请登录后立即修改密码。")
		log.Println("==================================================================")
	}
}

func randomPassword(n int) (string, error) {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789!@#%*"
	var sb strings.Builder
	for i := 0; i < n; i++ {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		sb.WriteByte(alphabet[v.Int64()])
	}
	return sb.String(), nil
}
