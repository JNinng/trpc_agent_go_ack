package ack

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"go.opentelemetry.io/otel/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"github.com/jninng/trpc_agent_go_ack/acktest"
)

// 链路字段用例的固定链路标识；期望值写死字面量，不经 String() 现算。
var (
	originTraceID = trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	originSpanID  = trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}
)

const (
	wantOriginTraceID = "0102030405060708090a0b0c0d0e0f10"
	wantOriginSpanID  = "0102030405060708"
)

// fullSpanContext 返回 TraceID 与 SpanID 齐全的 SpanContext。
func fullSpanContext() trace.SpanContext {
	return trace.SpanContext{}.WithTraceID(originTraceID).WithSpanID(originSpanID)
}

// originContext 构造以 sc 为链路上下文的可取消评估 ctx。
func originContext(sc trace.SpanContext) (context.Context, context.CancelFunc) {
	return context.WithCancel(trace.ContextWithSpanContext(context.Background(), sc))
}

// newOriginGateway 构造 delete_note 为 confirm 层级、预建会话的网关。
func newOriginGateway(t *testing.T) *Gateway {
	t.Helper()
	return newObserveGateway(t, &observeRecorder{},
		WithTiers(map[string]Tier{"delete_note": TierConfirm}))
}

// mustSinglePending 读取 observeSession 的待确认项并断言恰有一条。
func mustSinglePending(t *testing.T, g *Gateway) PendingItem {
	t.Helper()
	items, err := g.Pending(context.Background(), observeSession)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected exactly one pending item, got %d: %+v", len(items), items)
	}
	return items[0]
}

// TestPayloadOrigin_FullSpanContext_PendingQueryCarriesIDs 测试评估 ctx 带
// 完整 SpanContext 时，待确认查询项携带登记时的 trace id 与 span id。
func TestPayloadOrigin_FullSpanContext_PendingQueryCarriesIDs(t *testing.T) {
	g := newOriginGateway(t)
	ctx, cancel := originContext(fullSpanContext())
	defer cancel()

	done := blockInConfirm(t, g, ctx, "c_origin")
	item := mustSinglePending(t, g)

	cancel()
	mustSettle(t, done, tool.PermissionActionDeny)

	if item.OriginTraceID != wantOriginTraceID {
		t.Fatalf("OriginTraceID = %q, want %q", item.OriginTraceID, wantOriginTraceID)
	}
	if item.OriginSpanID != wantOriginSpanID {
		t.Fatalf("OriginSpanID = %q, want %q", item.OriginSpanID, wantOriginSpanID)
	}
}

// TestPayloadOrigin_TraceIDOnly_LeavesSpanIDEmpty 测试评估 ctx 只有 TraceID
// 时，待确认项记录 trace id，span id 留空。
func TestPayloadOrigin_TraceIDOnly_LeavesSpanIDEmpty(t *testing.T) {
	g := newOriginGateway(t)
	ctx, cancel := originContext(trace.SpanContext{}.WithTraceID(originTraceID))
	defer cancel()

	done := blockInConfirm(t, g, ctx, "c_origin")
	item := mustSinglePending(t, g)

	cancel()
	mustSettle(t, done, tool.PermissionActionDeny)

	if item.OriginTraceID != wantOriginTraceID {
		t.Fatalf("OriginTraceID = %q, want %q", item.OriginTraceID, wantOriginTraceID)
	}
	if item.OriginSpanID != "" {
		t.Fatalf("OriginSpanID must stay empty without span id, got %q", item.OriginSpanID)
	}
}

// TestPayloadOrigin_SpanIDOnly_LeavesTraceIDEmpty 测试评估 ctx 只有 SpanID
// 时，待确认项记录 span id，trace id 留空。
func TestPayloadOrigin_SpanIDOnly_LeavesTraceIDEmpty(t *testing.T) {
	g := newOriginGateway(t)
	ctx, cancel := originContext(trace.SpanContext{}.WithSpanID(originSpanID))
	defer cancel()

	done := blockInConfirm(t, g, ctx, "c_origin")
	item := mustSinglePending(t, g)

	cancel()
	mustSettle(t, done, tool.PermissionActionDeny)

	if item.OriginSpanID != wantOriginSpanID {
		t.Fatalf("OriginSpanID = %q, want %q", item.OriginSpanID, wantOriginSpanID)
	}
	if item.OriginTraceID != "" {
		t.Fatalf("OriginTraceID must stay empty without trace id, got %q", item.OriginTraceID)
	}
}

// TestPayloadOrigin_NoSpanContext_LeavesBothEmptyAndOmitsJSONKeys 测试评估
// ctx 不带链路上下文时，待确认项两字段为空，且序列化省略这两个键。
func TestPayloadOrigin_NoSpanContext_LeavesBothEmptyAndOmitsJSONKeys(t *testing.T) {
	g := newOriginGateway(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := blockInConfirm(t, g, ctx, "c_origin")
	item := mustSinglePending(t, g)

	cancel()
	mustSettle(t, done, tool.PermissionActionDeny)

	if item.OriginTraceID != "" || item.OriginSpanID != "" {
		t.Fatalf("origin fields must stay empty without span context, got %q / %q",
			item.OriginTraceID, item.OriginSpanID)
	}
	raw, err := json.Marshal(item.Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	for _, key := range []string{"originTraceId", "originSpanId"} {
		if _, ok := keys[key]; ok {
			t.Fatalf("payload JSON must omit %q: %s", key, raw)
		}
	}
}

// TestPayloadOrigin_LegacyStoredJSON_DecodesEmptyAndRecovers 测试存量指针
// （不含链路键的旧格式 JSON）在重启后的新网关上解码为空链路字段，且
// 恢复路径照常续跑。
func TestPayloadOrigin_LegacyStoredJSON_DecodesEmptyAndRecovers(t *testing.T) {
	ts := newTestStack(t, originRunSteps()...)
	ctx, cancel := context.WithCancel(context.Background())
	events := ts.runChat(t, ctx, testSession, "删除 n2")
	t.Cleanup(func() {
		cancel()
		drainRun(t, events)
	})
	waitFor(t, 5*time.Second, func() bool { return pendingCount(t, ts.gw) == 1 }, "pending confirmation")

	// 以旧版本写出的指针覆盖：不含链路键的原始 JSON。
	const legacy = `{"call_del":{"confirmationId":"call_del","toolCallId":"call_del","toolName":"delete_note",` +
		`"arguments":{"note_id":"n2"},"sessionId":"s-test","status":"pending","createdAt":1}}`
	if err := ts.svc.UpdateSessionState(context.Background(),
		session.Key{AppName: testAppName, UserID: testUser, SessionID: testSession},
		session.StateMap{StateKey: []byte(legacy)}); err != nil {
		t.Fatalf("seed legacy pending: %v", err)
	}

	// 模拟重启：同一会话存储之上的全新网关。
	stub := acktest.NewResumeRecorder()
	gw := New(ts.svc, WithApp(testAppName), WithUser(testUser), WithStaticTools(ts.notepad.tools()...))
	if err := gw.Bind(stub); err != nil {
		t.Fatalf("bind: %v", err)
	}

	items, err := gw.Pending(context.Background(), testSession)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected exactly one pending item, got %d: %+v", len(items), items)
	}
	if items[0].OriginTraceID != "" || items[0].OriginSpanID != "" {
		t.Fatalf("legacy pointer must decode empty origin fields, got %q / %q",
			items[0].OriginTraceID, items[0].OriginSpanID)
	}

	res, err := gw.Decide(context.Background(), Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	})
	if err != nil {
		t.Fatalf("legacy decide: %v", err)
	}
	if res.Path != PathRecovery {
		t.Fatalf("expected recovery path, got %q", res.Path)
	}
	if calls := stub.Calls(); len(calls) != 1 {
		t.Fatalf("expected exactly one resume call, got %d: %+v", len(calls), calls)
	}
}

// TestPayloadOrigin_FullSpanContext_PendingEventCarriesIDs 测试真实 AG-UI
// 运行的 pending 确认事件携带发起运行的 trace id 与 span id。
func TestPayloadOrigin_FullSpanContext_PendingEventCarriesIDs(t *testing.T) {
	ctx, cancel := originContext(fullSpanContext())
	defer cancel()
	ts, c := startOriginRun(t, ctx)

	p := c.next(t)

	if p.OriginTraceID != wantOriginTraceID {
		t.Fatalf("OriginTraceID = %q, want %q", p.OriginTraceID, wantOriginTraceID)
	}
	if p.OriginSpanID != wantOriginSpanID {
		t.Fatalf("OriginSpanID = %q, want %q", p.OriginSpanID, wantOriginSpanID)
	}

	settleOriginRun(t, ts)
}

// TestPayloadOrigin_FullSpanContext_TerminalEventKeepsIDs 测试同意结算发出
// 的终态确认事件保留登记时的链路字段，不随结算改写。
func TestPayloadOrigin_FullSpanContext_TerminalEventKeepsIDs(t *testing.T) {
	ctx, cancel := originContext(fullSpanContext())
	defer cancel()
	ts, c := startOriginRun(t, ctx)

	pending := c.next(t)
	if pending.Status != StatusPending {
		t.Fatalf("first confirmation event must be pending, got status %q", pending.Status)
	}

	settleOriginRun(t, ts)

	p := c.next(t)
	if p.Status != StatusApproved {
		t.Fatalf("confirmation event after approval must be approved, got status %q", p.Status)
	}
	if p.OriginTraceID != wantOriginTraceID {
		t.Fatalf("OriginTraceID = %q, want %q", p.OriginTraceID, wantOriginTraceID)
	}
	if p.OriginSpanID != wantOriginSpanID {
		t.Fatalf("OriginSpanID = %q, want %q", p.OriginSpanID, wantOriginSpanID)
	}
}

// originRunSteps 是链路事件用例的模型脚本：先 delete_note 工具调用
// （confirm 层级，阻塞待确认），再一段文本。
func originRunSteps() []acktest.Step {
	return []acktest.Step{
		{ToolCalls: []acktest.ToolCallSpec{{ID: deleteCallID, Name: "delete_note", Args: `{"note_id":"n2"}`}}},
		{Text: "已删除"},
	}
}

// startOriginRun 以 ctx（带链路上下文）经真实 aguirunner 起一次运行并
// 返回其测试栈与确认事件收集器。用例结束时结算仍阻塞的确认（断言失败
// 的兜底）并等待运行收尾、事件流排空。
func startOriginRun(t *testing.T, ctx context.Context) (*testStack, *confirmationCollector) {
	t.Helper()
	ts := newTestStack(t, originRunSteps()...)
	return ts, startRun(t, ts, ctx)
}

// startRun 以 ts 的 runner 经真实 aguirunner 起一次运行（静态身份的缺省
// 会话键；动态身份用例经 aguiOpts 注入用户解析器），返回确认事件收集器。
// 用例结束时结算仍阻塞的确认（断言失败的兜底）并等待运行收尾、事件流
// 排空。
func startRun(t *testing.T, ts *testStack, ctx context.Context, aguiOpts ...aguirunner.Option) *confirmationCollector {
	t.Helper()
	opts := append([]aguirunner.Option{
		aguirunner.WithAppName(testAppName),
		aguirunner.WithSessionService(ts.svc),
		aguirunner.WithRunOptionResolver(ts.gw.RunOptionResolver()),
	}, aguiOpts...)
	agui := aguirunner.New(ts.runner, opts...)
	ch, err := agui.Run(ctx, &adapter.RunAgentInput{
		ThreadID: testSession, RunID: "run-origin",
		Messages: []aguitypes.Message{{ID: "msg-1", Role: aguitypes.RoleUser, Content: "删除 n2"}},
	})
	if err != nil {
		t.Fatalf("agui run: %v", err)
	}
	c := newConfirmationCollector(ch)
	t.Cleanup(func() {
		_, _ = ts.gw.Decide(context.Background(), Decision{
			SessionID: testSession, ConfirmationID: deleteCallID, Approved: false,
		})
		c.wait(t)
	})
	return c
}

// settleOriginRun 以同意结算测试栈上阻塞的确认。
func settleOriginRun(t *testing.T, ts *testStack) {
	t.Helper()
	if _, err := ts.gw.Decide(context.Background(), Decision{
		SessionID: testSession, ConfirmationID: deleteCallID, Approved: true,
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
}

// confirmationCollector 在后台持续消费 AG-UI 事件流（避免事件循环阻塞），
// 把 tool_confirmation 自定义事件按到达次序投入带缓冲通道，其余事件只
// 记录类型供超时诊断。
type confirmationCollector struct {
	confirmations chan *aguievents.CustomEvent
	drained       chan struct{}
	mu            sync.Mutex
	seen          []string // 已见事件类型
}

func newConfirmationCollector(ch <-chan aguievents.Event) *confirmationCollector {
	c := &confirmationCollector{
		confirmations: make(chan *aguievents.CustomEvent, 16),
		drained:       make(chan struct{}),
	}
	go func() {
		defer close(c.drained)
		for ev := range ch {
			c.note(ev)
			if ce, ok := ev.(*aguievents.CustomEvent); ok && ce.Name == EventName {
				c.confirmations <- ce
			}
		}
	}()
	return c
}

// note 记录事件类型，供超时诊断。
func (c *confirmationCollector) note(ev aguievents.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, string(ev.Type()))
}

// next 等待下一条 tool_confirmation 事件并还原其 Payload。
func (c *confirmationCollector) next(t *testing.T) Payload {
	t.Helper()
	select {
	case ev := <-c.confirmations:
		return confirmationPayload(t, ev)
	case <-time.After(5 * time.Second):
		c.mu.Lock()
		seen := append([]string(nil), c.seen...)
		c.mu.Unlock()
		t.Fatalf("timeout waiting for %s event; seen events: %v", EventName, seen)
		return Payload{}
	}
}

// wait 等待事件流排空（运行收尾）。
func (c *confirmationCollector) wait(t *testing.T) {
	t.Helper()
	select {
	case <-c.drained:
	case <-time.After(5 * time.Second):
		t.Error("timeout waiting for AG-UI run to finish")
	}
}

// confirmationPayload 还原确认事件携带的 Payload：进程内 Value 即
// Payload 结构体值。
func confirmationPayload(t *testing.T, ev *aguievents.CustomEvent) Payload {
	t.Helper()
	p, ok := ev.Value.(Payload)
	if !ok {
		t.Fatalf("unexpected %s value type %T", EventName, ev.Value)
	}
	return p
}

// drainRun 排空运行事件流并等待运行收尾。
func drainRun(t *testing.T, events <-chan *event.Event) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		assistantText(events)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("timeout waiting for run to finish")
	}
}
