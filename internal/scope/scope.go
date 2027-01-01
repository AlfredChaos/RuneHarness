// Package scope 定义随 ctx 传播的租户上下文：信任根由调用方代码注入，
// 模型生成的工具参数永远接触不到它——租户隔离是函数侧事实而非约定。
package scope

import (
	"context"
	"errors"
)

// ctxKey 是 Scope 在 ctx 中的私有键；包外无法伪造。
type ctxKey struct{}

// turnCtxKey 承载当前轮次 id（runner slot 注入），供工具记账/日志关联。
type turnCtxKey struct{}

// TurnInitiator 是发起当前轮的会话消息行（runner slot 写入、工具读取）：
// 由 slot 在落库本轮发起行之后写入 ctx，是发起人身份的唯一权威来源，
// 不依赖从消息历史里猜测（崩溃残留、PreChat 注入都会让行序列有歧义）。
type TurnInitiator struct {
	MessageID int64
	Kind      string // "msg" | "inject"
}

// 发起行 kind 取值（与 messages 表 kind 列一致）。
const (
	TurnInitiatorMsg    = "msg"
	TurnInitiatorInject = "inject"
)

// turnInitiatorKey 承载当前轮的发起行 id/kind。
type turnInitiatorKey struct{}

// Scope 是一次调用链上的租户边界：谁的数据、写到哪个会话、文件操作落在哪。
// 四个字段的用途：TenantID 决定可见数据范围（隔离边界）；
// SessionID 决定消息写入目标（子代理 spawn 时被替换，见 WithSession）；
// Workspace 是文件工具的根目录（本地 = cwd，云端每租户一根）；
// SubjectID 是记忆层的"当前用户"维度（subject 空间的归属者，云端按
// auth 主体填，本地 CLI 留空回落 local-user）。
type Scope struct {
	TenantID  string
	SessionID string
	Workspace string
	SubjectID string
	ChatID    string // 外部渠道会话；cron 落盘时记下，到点把结果写回该 chat
	// System 是特权位：true 时 session/memory 存储层跳过 tenant 过滤。
	// 只有 SystemScope() 能置位——业务代码和 HTTP 请求路径拿不到这个
	// 构造器，跨租户遍历被锁在进程装配层。
	System bool
}

// ErrMissing 表示 ctx 中没有可用 scope：装配遗漏属于 bug，显式失败好过
// 静默归错租户。不提供"默认租户"兜底。
var ErrMissing = errors.New("scope: not found in context")

// WithScope 把完整 scope 注入 ctx，由进程入口（main / 云端请求入口）调用。
func WithScope(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// WithSession 只换绑 SessionID（子代理 spawn 后写自己的 session），
// TenantID / Workspace 原样继承。
func WithSession(ctx context.Context, sessionID string) context.Context {
	s, _ := ctx.Value(ctxKey{}).(Scope)
	s.SessionID = sessionID
	return context.WithValue(ctx, ctxKey{}, s)
}

// FromContext 读取 scope。ctx 未注入或 TenantID 为空时返回 ErrMissing；
// SessionID / Workspace 是否需要非空由各消费方自行校验（如 CreateSession
// 时 SessionID 尚未生成是合法的）。
func FromContext(ctx context.Context) (Scope, error) {
	s, ok := ctx.Value(ctxKey{}).(Scope)
	if !ok || s.TenantID == "" {
		return Scope{}, ErrMissing
	}
	return s, nil
}

// WithTurnID 把当前轮次 id 放进 ctx；轮外调用不设置，TurnIDFromContext
// 返回空串。
func WithTurnID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, turnCtxKey{}, id)
}

// TurnIDFromContext 返回当前轮次 id；轮外调用返回空串。
func TurnIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(turnCtxKey{}).(string)
	return id
}

// WithTurnInitiator 把当前轮的发起消息行 id/kind 放进 ctx（runner slot
// 在落库发起行之后调用）。
func WithTurnInitiator(ctx context.Context, id int64, kind string) context.Context {
	return context.WithValue(ctx, turnInitiatorKey{}, TurnInitiator{MessageID: id, Kind: kind})
}

// TurnInitiatorFromContext 返回当前轮的发起消息行；轮外/遗留调度路径没
// 写入时 ok=false。
func TurnInitiatorFromContext(ctx context.Context) (TurnInitiator, bool) {
	v, ok := ctx.Value(turnInitiatorKey{}).(TurnInitiator)
	return v, ok
}

// SystemTenant 是平台后台组件（dream 消化、cron 点火）的保留租户标识。
// 它不属于任何真实用户：系统组件以 SystemScope 遍历全租户数据，
// 但落库/通知按数据自带归属回填真实租户。
const SystemTenant = "system"

// System 是特权标记：session/memory 存储层见到它跳过 tenant 过滤。
// 只允许进程装配处（main.go 挂后台组件）经 SystemScope() 构造；HTTP 请求
// 路径拿不到——auth 解析出的 Token 无此字段，隔离边界在类型层成立。
func SystemScope(workspace string) Scope {
	return Scope{TenantID: SystemTenant, Workspace: workspace, System: true}
}
