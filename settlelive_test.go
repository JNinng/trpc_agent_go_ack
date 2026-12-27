package ack

import (
	"context"
	"errors"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"github.com/jninng/trpc_agent_go_ack/acktest"
)

// 跨身份用例的固定身份：ownerUser 发起运行并登记确认，deciderUser 提交
// 决定——动态身份（WithUserFunc）下两次请求解析出的 uid 不同。
const (
	ownerUser   = "u1"
	deciderUser = "u2"
)

// ctxKeyUser 是向 ctx 注入身份的键，等价宿主鉴权中间件写入 ctx 的鉴权
// 结果。
type ctxKeyUser struct{}

// asUser 返回携带 uid 身份的 ctx。
func asUser(ctx context.Context, uid string) context.Context {
	return context.WithValue(ctx, ctxKeyUser{}, uid)
}

// userFromCtx 取 ctx 中的身份，缺失返回空串；跨身份用例的网关经
// WithUserFunc 挂载它。
func userFromCtx(ctx context.Context, _ string) string {
	uid, _ := ctx.Value(ctxKeyUser{}).(string)
	return uid
}

// resolveCtxUser 是跨身份用例的 AG-UI runner 用户解析器：会话键用户与
// 网关身份同源于 ctx（I15）。
func resolveCtxUser(ctx context.Context, _ *adapter.RunAgentInput) (string, error) {
	return userFromCtx(ctx, ""), nil
}

// newCrossUserGateway 构造动态身份网关：delete_note 为 confirm 层级，
// 属主 ownerUser 名下预建 testSession 会话，使指针持久化路径可用。
func newCrossUserGateway(t *testing.T, opts ...Option) (*Gateway, GrantSource) {
	t.Helper()
	svc := inmemory.NewSessionService()
	grants := MemoryGrants()
	createSession(t, svc, session.Key{AppName: testAppName, UserID: ownerUser, SessionID: testSession})
	base := []Option{
		WithApp(testAppName),
		WithUserFunc(userFromCtx),
		WithTiers(map[string]Tier{"delete_note": TierConfirm}),
		WithGrants(grants),
		WithLogger(discardLogger()),
	}
	return New(svc, append(base, opts...)...), grants
}

// ownerCtx 返回携带属主身份的可取消评估 ctx。
func ownerCtx() (context.Context, context.CancelFunc) {
	return context.WithCancel(asUser(context.Background(), ownerUser))
}

// blockAsOwner 以属主身份经 PolicyFor 驱动一次 delete_note 调用并等待其
// 阻塞登记，返回读取结算结果的通道。
func blockAsOwner(t *testing.T, g *Gateway, ctx context.Context, id string) <-chan observeOutcome {
	t.Helper()
	done := make(chan observeOutcome, 1)
	go func() {
		dec, err := observeCall(ctx, g,
			ToolCall{SessionID: testSession, ToolCallID: id, ToolName: "delete_note"})
		done <- observeOutcome{dec, err}
	}()
	waitFor(t, 5*time.Second, func() bool {
		items, err := g.Pending(ctx, testSession)
		return err == nil && len(items) == 1
	}, "pending confirmation")
	return done
}

// decideAs 以 uid 身份提交决定。
func decideAs(g *Gateway, uid string, d Decision) (DecideResult, error) {
	return g.Decide(asUser(context.Background(), uid), d)
}

// ownerPending 读取属主视角的待确认项。
func ownerPending(t *testing.T, g *Gateway) []PendingItem {
	t.Helper()
	items, err := g.Pending(asUser(context.Background(), ownerUser), testSession)
	if err != nil {
		t.Fatalf("owner pending: %v", err)
	}
	return items
}

// startOwnerRun 以属主身份经真实 aguirunner 起一次运行并返回其测试栈与
// 确认事件收集器；网关身份取自 ctx，runner 的会话键用户同源（I15）。
func startOwnerRun(t *testing.T) (*testStack, *confirmationCollector) {
	t.Helper()
	ts := newTestStackAs(t, WithUserFunc(userFromCtx), originRunSteps()...)
	c := startRun(t, ts, asUser(context.Background(), ownerUser),
		aguirunner.WithUserIDResolver(resolveCtxUser))
	return ts, c
}

// deleteCalls 在锁内读取 delete_note 的调用记录（每次调用一条）。
func deleteCalls(n *testNotepad) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.DeleteCalls...)
}

// TestSettleLive_CrossUserDecideApprove_ClearsOwnerPending 测试属主登记、
// 他人同意：决定经 live 路径生效，属主会话的待确认指针被清除。
func TestSettleLive_CrossUserDecideApprove_ClearsOwnerPending(t *testing.T) {
	g, _ := newCrossUserGateway(t)
	ctx, cancel := ownerCtx()
	defer cancel()
	done := blockAsOwner(t, g, ctx, deleteCallID)

	res, err := decideAs(g, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	})
	if err != nil || res.Path != PathLive {
		t.Fatalf("cross-user approve: %+v %v", res, err)
	}
	mustSettle(t, done, tool.PermissionActionAllow)

	if items := ownerPending(t, g); len(items) != 0 {
		t.Fatalf("owner pending must be cleared by a live decision, got %+v", items)
	}
}

// TestSettleLive_CrossUserDecideDeny_ClearsOwnerPending 测试属主登记、
// 他人拒绝：拒绝同样经 live 路径结算，属主会话的待确认指针被清除。
func TestSettleLive_CrossUserDecideDeny_ClearsOwnerPending(t *testing.T) {
	g, _ := newCrossUserGateway(t)
	ctx, cancel := ownerCtx()
	defer cancel()
	done := blockAsOwner(t, g, ctx, deleteCallID)

	res, err := decideAs(g, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: false,
	})
	if err != nil || res.Path != PathLive {
		t.Fatalf("cross-user deny: %+v %v", res, err)
	}
	mustSettle(t, done, tool.PermissionActionDeny)

	if items := ownerPending(t, g); len(items) != 0 {
		t.Fatalf("owner pending must be cleared by a live decision, got %+v", items)
	}
}

// TestSettleLive_CrossUserRememberApprove_GrantOwnedByOwnerNotDecider 测试
// 他人携带 Remember 同意：许可归属会话属主，CreatedBy 记决定者，决定者
// 名下无许可。
func TestSettleLive_CrossUserRememberApprove_GrantOwnedByOwnerNotDecider(t *testing.T) {
	g, grants := newCrossUserGateway(t)
	ctx, cancel := ownerCtx()
	defer cancel()
	done := blockAsOwner(t, g, ctx, deleteCallID)

	if _, err := decideAs(g, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true, Remember: ScopeSession,
	}); err != nil {
		t.Fatalf("cross-user approve with remember: %v", err)
	}
	mustSettle(t, done, tool.PermissionActionAllow)

	gr, ok := grants.Lookup(context.Background(), GrantQuery{
		UserID: ownerUser, SessionID: testSession, ToolName: "delete_note"})
	if !ok {
		t.Fatal("remember grant must be owned by the session owner")
	}
	if gr.UserID != ownerUser || gr.CreatedBy != deciderUser {
		t.Fatalf("grant owner/creator = %q/%q, want %q/%q",
			gr.UserID, gr.CreatedBy, ownerUser, deciderUser)
	}
	if _, ok := grants.Lookup(context.Background(), GrantQuery{
		UserID: deciderUser, SessionID: testSession, ToolName: "delete_note"}); ok {
		t.Fatal("decider must not own the remember grant")
	}
}

// TestSettleLive_CrossUserRememberApprove_ExplicitDecidedByOnlyInCreatedBy
// 测试决定显式指定 DecidedBy：许可仍归属会话属主，指定值只进 CreatedBy。
func TestSettleLive_CrossUserRememberApprove_ExplicitDecidedByOnlyInCreatedBy(t *testing.T) {
	const approver = "approver"
	g, grants := newCrossUserGateway(t)
	ctx, cancel := ownerCtx()
	defer cancel()
	done := blockAsOwner(t, g, ctx, deleteCallID)

	if _, err := decideAs(g, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID,
		Approved: true, Remember: ScopeSession, DecidedBy: approver,
	}); err != nil {
		t.Fatalf("cross-user approve with explicit decided by: %v", err)
	}
	mustSettle(t, done, tool.PermissionActionAllow)

	gr, ok := grants.Lookup(context.Background(), GrantQuery{
		UserID: ownerUser, SessionID: testSession, ToolName: "delete_note"})
	if !ok {
		t.Fatal("remember grant must be owned by the session owner")
	}
	if gr.UserID != ownerUser || gr.CreatedBy != approver {
		t.Fatalf("grant owner/creator = %q/%q, want %q/%q", gr.UserID, gr.CreatedBy, ownerUser, approver)
	}
}

// TestSettleLive_CrossUserRememberApprove_OwnerNextCallHitsGrant 测试他人
// 携带 Remember 同意后，属主在同会话的下一次同类调用命中许可直接放行。
func TestSettleLive_CrossUserRememberApprove_OwnerNextCallHitsGrant(t *testing.T) {
	rec := &observeRecorder{}
	g, _ := newCrossUserGateway(t, WithPermissionObserver(rec.record))
	ctx, cancel := ownerCtx()
	defer cancel()
	done := blockAsOwner(t, g, ctx, "call_first")

	if _, err := decideAs(g, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: "call_first", Approved: true, Remember: ScopeSession,
	}); err != nil {
		t.Fatalf("cross-user approve with remember: %v", err)
	}
	mustSettle(t, done, tool.PermissionActionAllow)

	nextCtx, cancelNext := context.WithCancel(asUser(context.Background(), ownerUser))
	defer cancelNext()
	next := make(chan observeOutcome, 1)
	go func() {
		dec, err := observeCall(nextCtx, g,
			ToolCall{SessionID: testSession, ToolCallID: "call_next", ToolName: "delete_note"})
		next <- observeOutcome{dec, err}
	}()
	select {
	case o := <-next:
		if o.err != nil || o.dec.Action != tool.PermissionActionAllow {
			t.Fatalf("owner's next call must be allowed, got %+v %v", o.dec, o.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owner's next call must not block on confirmation")
	}

	e, _ := mustSingleEvent(t, rec)
	if !e.Allowed || e.Basis != BasisGrant {
		t.Fatalf("owner's next call must be allowed by grant, got %+v", e)
	}
}

// TestSettleLive_CrossUserApprove_ToolExecutesOnce 测试他人同意唤醒原运行：
// 工具在原运行内执行且只执行一次。
func TestSettleLive_CrossUserApprove_ToolExecutesOnce(t *testing.T) {
	ts, c := startOwnerRun(t)
	c.next(t)

	if _, err := decideAs(ts.gw, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	}); err != nil {
		t.Fatalf("cross-user approve: %v", err)
	}
	c.wait(t)

	if got := deleteCalls(ts.notepad); len(got) != 1 || got[0] != "n2" {
		t.Fatalf("expected delete_note executed exactly once, got %v", got)
	}
}

// TestSettleLive_CrossUserApprove_TerminalEventRecordsDecider 测试他人同意
// 的终态确认事件 decidedBy 记决定者（留空时取决定请求的身份）。
func TestSettleLive_CrossUserApprove_TerminalEventRecordsDecider(t *testing.T) {
	ts, c := startOwnerRun(t)
	pending := c.next(t)
	if pending.Status != StatusPending || pending.DecidedBy != "" {
		t.Fatalf("first confirmation event must be pending without decider, got %+v", pending)
	}

	if _, err := decideAs(ts.gw, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	}); err != nil {
		t.Fatalf("cross-user approve: %v", err)
	}

	p := c.next(t)
	if p.Status != StatusApproved {
		t.Fatalf("confirmation event after approval must be approved, got status %q", p.Status)
	}
	if p.DecidedBy != deciderUser {
		t.Fatalf("terminal event decidedBy = %q, want decider %q", p.DecidedBy, deciderUser)
	}
	c.wait(t)
}

// TestSettleLive_CrossUserApprove_OwnerRedecideReturnsNotFound 测试他人同意
// 后属主以同一确认 ID 再决定：返回 ErrNotFound，不代执行、不续跑。
func TestSettleLive_CrossUserApprove_OwnerRedecideReturnsNotFound(t *testing.T) {
	ts, c := startOwnerRun(t)
	c.next(t)
	stub := acktest.NewResumeRecorder()
	if err := ts.gw.Bind(stub); err != nil {
		t.Fatalf("bind: %v", err)
	}

	if _, err := decideAs(ts.gw, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	}); err != nil {
		t.Fatalf("cross-user approve: %v", err)
	}
	c.wait(t)

	res, err := decideAs(ts.gw, ownerUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner re-decide on a settled confirmation: %+v %v, want ErrNotFound", res, err)
	}
	if calls := stub.Calls(); len(calls) != 0 {
		t.Fatalf("settled confirmation must not resume, got %+v", calls)
	}
	if got := deleteCalls(ts.notepad); len(got) != 1 {
		t.Fatalf("tool must stay executed exactly once after re-decide, got %v calls", got)
	}
}

// TestSettleLive_CrossUserDeny_ToolNotExecuted 测试他人拒绝：原运行以拒绝
// 结算，工具不执行。
func TestSettleLive_CrossUserDeny_ToolNotExecuted(t *testing.T) {
	ts, c := startOwnerRun(t)
	c.next(t)

	if _, err := decideAs(ts.gw, deciderUser, Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: false,
	}); err != nil {
		t.Fatalf("cross-user deny: %v", err)
	}
	c.wait(t)

	if got := deleteCalls(ts.notepad); len(got) != 0 {
		t.Fatalf("cross-user deny must not execute the tool, got %v calls", got)
	}
}
