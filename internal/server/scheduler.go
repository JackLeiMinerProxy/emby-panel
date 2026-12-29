package server

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/emby"
	"embypanel/internal/models"
	"embypanel/internal/store"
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
					a.LoginGuard.Cleanup()
					lastCleanup = time.Now()
				}
			}
		}
	}()
}

// expireSweep 到期自动禁用 + 同步 Emby + 禁用状态对账（H3）。
// 即使本轮没有新到期用户，对账仍要执行：兜底纠正此前同步失败的禁用。
func (a *App) expireSweep(ctx context.Context) {
	users, err := a.Store.ExpireSweep(ctx)
	if err != nil {
		logErr("scheduler.expire", err)
		return
	}
	cli, err := a.Emby(ctx)
	if err != nil {
		logErr("scheduler.expire.emby", err)
	}
	for _, u := range users {
		if cli != nil && cli.Configured() {
			if err := cli.SetDisabled(ctx, u.EmbyUserID, true); err != nil {
				logErr("scheduler.expire.disable", err)
				a.Store.Audit(ctx, models.AuditLog{
					ActorType: "system", ActorName: "scheduler",
					Action: "expire_emby_sync_failed", TargetType: "user", TargetID: fmt.Sprintf("%d", u.ID),
					Detail: "到期禁用同步 Emby 失败（对账任务自动重试）: " + u.Username,
				})
			}
		}
		a.Store.Audit(ctx, models.AuditLog{
			ActorType: "system", ActorName: "scheduler",
			Action: "expire_auto_disable", TargetType: "user", TargetID: fmt.Sprintf("%d", u.ID),
			Detail: "到期自动禁用（非白名单）: " + u.Username,
		})
	}
	if len(users) > 0 {
		log.Printf("[scheduler] 到期自动禁用 %d 个用户", len(users))
	}
	if cli != nil && cli.Configured() {
		a.reconcileEmbyDisabled(ctx, cli)
	}
}

// reconcileEmbyDisabled H3 对账兜底：本地已禁用（非白名单、非 local- 占位）但
// Emby 侧仍启用的用户，逐个纠正；失败记审计，下轮检测自动重试。
func (a *App) reconcileEmbyDisabled(ctx context.Context, cli *emby.Client) {
	users, err := a.Store.DisabledNonWhitelist(ctx)
	if err != nil {
		logErr("scheduler.reconcile.query", err)
		return
	}
	for _, u := range users {
		ru, err := cli.GetUser(ctx, u.EmbyUserID)
		if err != nil {
			logErr("scheduler.reconcile.get", err)
			continue
		}
		if ru.IsDisabled() {
			continue
		}
		if err := cli.SetDisabled(ctx, u.EmbyUserID, true); err != nil {
			logErr("scheduler.reconcile.disable", err)
			a.Store.Audit(ctx, models.AuditLog{
				ActorType: "system", ActorName: "scheduler",
				Action: "expire_emby_sync_failed", TargetType: "user", TargetID: fmt.Sprintf("%d", u.ID),
				Detail: "禁用对账同步 Emby 失败（下轮自动重试）: " + u.Username,
			})
			continue
		}
		a.Store.Audit(ctx, models.AuditLog{
			ActorType: "system", ActorName: "scheduler",
			Action: "expire_emby_reconciled", TargetType: "user", TargetID: fmt.Sprintf("%d", u.ID),
			Detail: "禁用对账：Emby 侧重新禁用 " + u.Username,
		})
	}
}

// shouldResetMonthly M1：不再限定「1 号当天」，只要标记落后于当前月份即补做，
// 服务停机跨月后启动会在下一个检测周期自动重置（幂等标记防重复）。
func shouldResetMonthly(last string, now time.Time) bool {
	return last != now.Format("2006-01")
}

// monthlyResetIfDue 每月重置当月求片计数（L2：重置+标记+审计单事务提交）。
func (a *App) monthlyResetIfDue(ctx context.Context) {
	now := time.Now()
	mark := now.Format("2006-01")
	last, err := a.Store.GetConfig(ctx, "last_monthly_reset")
	if err != nil {
		logErr("scheduler.monthly.read", err)
		return
	}
	if !shouldResetMonthly(last, now) {
		return
	}
	var n int
	err = a.Store.InTx(ctx, func(tx pgx.Tx) error {
		var e error
		n, e = store.ResetMonthlyUsageTx(ctx, tx)
		if e != nil {
			return e
		}
		if e := store.SetConfigTx(ctx, tx, "last_monthly_reset", mark); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, models.AuditLog{
			ActorType: "system", ActorName: "scheduler",
			Action: "monthly_quota_reset", TargetType: "system", TargetID: mark,
			Detail: fmt.Sprintf("每月重置：清零 %d 个用户的当月已用求片计数（首次赠送不重复发放）", n),
		})
	})
	if err != nil {
		logErr("scheduler.monthly.reset", err)
		return
	}
	log.Printf("[scheduler] 月度重置完成，清零 %d 个用户", n)
}
