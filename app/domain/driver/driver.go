// Package driver 定义外部 Agent 驱动向协同房间暴露的最小通用能力契约。
package driver

import "context"

// Capabilities 描述单次驱动配置解析得到的外部驱动固有能力。
type Capabilities struct {
	// Canonical 为解析别名后的驱动规范主名称。
	Canonical string
	// SupportsSpawn 表示该驱动是否具备程序化拉起新会话的能力。
	SupportsSpawn bool
	// SupportsWake 表示该驱动是否具备 L3 自动唤醒既有会话的能力。
	SupportsWake bool
}

// SpawnInput 描述发起一次外部会话预检与启动所需的最小调用上下文。
type SpawnInput struct {
	// Driver 为调用方指定的驱动名称或别名。
	Driver string
	// Room 为目标协同房间名，供驱动模板渲染。
	Room string
	// Handle 为目标成员句柄，供驱动模板渲染。
	Handle string
	// Prompt 为由调用方构造好的首轮协作引导提示词。
	Prompt string
	// CWD 为目标会话的工作目录。
	CWD string
	// Model 为可选模型覆盖参数。
	Model string
	// BaseURL 为可选本地 HTTP 驱动端点覆盖值。
	BaseURL string
}

// SpawnPlan 表示单次驱动配置解析与预检的结果。
// Start 为 nil 表示驱动不支持程序化召入，调用方应登记成员并返回手动邀请提示。
type SpawnPlan struct {
	// Canonical 为解析后的驱动规范主名称。
	Canonical string
	// SupportsWake 表示该驱动是否具备 L3 自动唤醒能力。
	SupportsWake bool
	// PreAssignedID 为预检阶段已提前生成的外部会话 ID（未预分配时为空）。
	PreAssignedID string
	// ResolvedBaseURL 为预检阶段解析得到的本地 HTTP 驱动基准地址（非 HTTP 模式为空）。
	ResolvedBaseURL string
	// Start 启动已预检的外部回合；同步返回非空 sessionID 与超窗后调用 onLateSessionID 严格互斥，
	// 同步窗口失败或取消时立即中止后台回合并封死回调。
	Start func(ctx context.Context, onLateSessionID func(ctx context.Context, sessionID string)) (sessionID string, err error)
}

// WakeInput 描述对既有外部会话执行单次 L3 唤醒投递所需的最小上下文。
type WakeInput struct {
	// Driver 为目标成员绑定的规范驱动名称。
	Driver string
	// SessionID 为外部宿主会话唯一标识。
	SessionID string
	// Room 为触发唤醒的房间名，供模板渲染。
	Room string
	// Handle 为目标成员句柄名，供模板渲染。
	Handle string
	// CWD 为目标成员工作目录。
	CWD string
	// Prompt 为由调用方构造好的唤醒通知提示词。
	Prompt string
	// Model 为可选模型覆盖参数。
	Model string
	// BaseURL 为可选已绑定本地 HTTP 驱动基准地址。
	BaseURL string
}

// Runtime 是外部驱动引擎向调用方暴露的最小通用能力契约。
type Runtime interface {
	// Inspect 解析驱动名或别名并返回其固有能力。
	Inspect(name string) (Capabilities, error)
	// PrepareSpawn 完成单次配置解析与外部预检，返回可执行的 SpawnPlan。
	PrepareSpawn(ctx context.Context, in SpawnInput) (SpawnPlan, error)
	// Wake 对既有外部会话同步执行一次 L3 唤醒投递。
	Wake(ctx context.Context, in WakeInput) error
}
