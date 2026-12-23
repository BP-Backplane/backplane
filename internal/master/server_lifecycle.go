// server_lifecycle.go — Server 存储迁移生命周期协调（ErrServerClosing/migrationRefs/begin/end/cancel/校验）。

package master

import (
	"context"
	"errors"
)

// ErrServerClosing 表示 Server.Close 已开始关闭：此后新迁移一律拒绝（503），
// 在途迁移被 cancelMigrationContexts 取消并整体失败。
var ErrServerClosing = errors.New("server 正在关闭")

// migrationRefs 是一次存储迁移启动时快照持有的全部必需子系统引用（R6-C P1-03）。
// 迁移全程使用这份快照而非中途 Load：Close 摘除指针后迁移仍持有有效引用，
// 且每个导出阶段检查 ctx.Err()，取消/失败时整体报错——绝不静默跳过告警/审计导出。
type migrationRefs struct {
	alertStore *AlertStore
	auditStore *AuditStore
	wsTargets  *webservicesTargetStore
}

// beginMigration 注册一次存储迁移：Server 已 closing 时拒绝（ErrServerClosing），
// 否则派生可取消 ctx 并登记 migrationWG 与取消函数。返回的 cancel 由调用方在
// 迁移结束时 defer 调用；mctx 会被 Server.Close 的 cancelMigrationContexts 取消。
//
// R7-C（P1-03）gen 在准入时（migrationMu 内）递增分配：并发迁移 A、B 各自拿到
// 严格唯一的 key——旧实现 gen 在 endMigration 递增，A/B 并发时共享同一 key，
// 先结束者 delete 掉的取消函数属于后结束者，Close 取消会丢失（B 取消后 A 的
// ctx 仍存活，migrationWG.Wait 直至迁移自然结束才返回）。
func (s *Server) beginMigration(ctx context.Context) (context.Context, context.CancelFunc, migrationRefs, uint64, error) {
	s.migrationMu.Lock()
	if s.closing {
		s.migrationMu.Unlock()
		return nil, nil, migrationRefs{}, 0, ErrServerClosing
	}
	gen := s.migrationGen
	s.migrationGen++
	s.migrationWG.Add(1)
	mctx, cancel := context.WithCancel(ctx)
	s.migrationCancels[gen] = cancel
	refs := migrationRefs{
		alertStore: s.alertStore.Load(),
		auditStore: s.auditStore.Load(),
		wsTargets:  s.wsTargets,
	}
	s.migrationMu.Unlock()
	return mctx, cancel, refs, gen, nil
}

// endMigration 注销一次迁移（与 beginMigration 的 Add(1) 配对）：仅删除自己的
// gen 条目，gen 分配在 beginMigration 准入时已完成（R7-C）。
func (s *Server) endMigration(gen uint64) {
	s.migrationMu.Lock()
	delete(s.migrationCancels, gen)
	s.migrationMu.Unlock()
	s.migrationWG.Done()
}

// cancelMigrationContexts 取消全部在途迁移的 ctx（Server.Close 在置 closing 后、
// migrationWG.Wait 前调用）：迁移内部各导出阶段检查 ctx.Err()，被取消的迁移在
// 下一阶段整体失败返回错误，绝不静默跳过告警/审计导出。
func (s *Server) cancelMigrationContexts() {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	for _, cancel := range s.migrationCancels {
		cancel()
	}
}

// requireMigrationStores 校验迁移必需的告警/审计子系统引用齐备（初始化降级时
// alertStore/auditStore 为 nil）：缺失即整体失败，绝不静默跳过对应导出。
func requireMigrationStores(refs migrationRefs) error {
	if refs.alertStore == nil {
		return errors.New("告警存储未初始化，无法迁移告警数据")
	}
	if refs.auditStore == nil {
		return errors.New("审计存储未初始化，无法迁移审计数据")
	}
	return nil
}

// checkMigrationCtx 在迁移各导出阶段之间检查 ctx：被取消（含 Server.Close 取消）
// 或调用方超时即中断迁移，返回 ctx.Err() 供上层包装为失败。
func checkMigrationCtx(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}
