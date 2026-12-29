package server

import (
	"context"
	"fmt"
	"log"
	"time"

	"embypanel/internal/models"
)

// StartScheduler 后台定时任务（单实例部署，随服务进程运行）：
//  1. 到期检测：按系统配置周期扫描，仅非白名单用户到期自动禁用，
//     并同步调用 Emby API 禁用；白名单完全跳过。
//  2. 每月 1 号：逐个重置全部用户当月已用求片计数（事务内逐行执行）。
//     用 last_monthly_reset=YYYY-MM 标记防止重复重置；服务停机跨月后
//     启动会在下一个检测周期补做。首次赠送是一次性的，不会被重复发放。
//  3. 会话与限流桶定期清理。
func (a *App) StartScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		lastSweep := time.Time{}
		lastCleanup := time.Now()
		// 启动后先做一次到期检测
		a.expireSweep(ctx)
		lastSweep = time.Now()
		a.monthlyResetIfDue(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				bc, err := a.Biz(ctx)
				if err != nil {
					logErr("scheduler.config", err)
					continue
				}
				interval := time.Duration(bc.ExpireCheckIntervalMinutes) * time.Minute
				if time.Since(lastSweep) >= interval {
					a.expireSweep(ctx)
					lastSweep = time.Now()
				}
				a.monthlyResetIfDue(ctx)
				if time.Since(lastCleanup) >= 10*time.Minute {
					a.Sessions.Cleanup()
					a.Limiter.Cleanup()
					lastCleanup = time.Now()
				}
			}
		}
	}()
}

// expireSweep 到期自动禁用 + 同步 Emby。
func (a *App) expireSweep(ctx context.Context) {
	users, err := a.Store.ExpireSweep(ctx)
	if err != nil {
		logErr("scheduler.expire", err)
		return
	}
	if len(users) == 0 {
		return
	}
	cli, err := a.Emby(ctx)
	if err != nil {
		logErr("scheduler.expire.emby", err)
	}
	for _, u := range users {
		if cli != nil && cli.Configured() {
			if err := cli.SetDisabled(ctx, u.EmbyUserID, true); err != nil {
				log.Printf("[scheduler] 同步禁用 Emby 用户 %s 失败: %v", u.EmbyUserID, err)
			}
		}
		a.Store.Audit(ctx, models.AuditLog{
			ActorType: "system", ActorName: "scheduler",
			Action: "expire_auto_disable", TargetType: "user", TargetID: fmt.Sprintf("%d", u.ID),
			Detail: "到期自动禁用（非白名单）: " + u.Username,
		})
	}
	log.Printf("[scheduler] 到期自动禁用 %d 个用户", len(users))
}

// monthlyResetIfDue 每月 1 号重置当月求片计数（幂等标记防重复）。
func (a *App) monthlyResetIfDue(ctx context.Context) {
	now := time.Now()
	if now.Day() != 1 {
		return
	}
	mark := now.Format("2006-01")
	last, err := a.Store.GetConfig(ctx, "last_monthly_reset")
	if err != nil {
		logErr("scheduler.monthly.read", err)
		return
	}
	if last == mark {
		return
	}
	n, err := a.Store.ResetMonthlyUsage(ctx)
	if err != nil {
		logErr("scheduler.monthly.reset", err)
		return
	}
	if err := a.Store.SetConfig(ctx, "last_monthly_reset", mark); err != nil {
		logErr("scheduler.monthly.mark", err)
		return
	}
	a.Store.Audit(ctx, models.AuditLog{
		ActorType: "system", ActorName: "scheduler",
		Action: "monthly_quota_reset", TargetType: "system", TargetID: mark,
		Detail: fmt.Sprintf("每月重置：清零 %d 个用户的当月已用求片计数（首次赠送不重复发放）", n),
	})
	log.Printf("[scheduler] 月度重置完成，清零 %d 个用户", n)
}
