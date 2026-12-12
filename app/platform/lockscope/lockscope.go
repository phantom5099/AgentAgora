// Package lockscope 提供基于闭包的临界区执行原语。
//
// 独占设计秘密：加锁与解锁成对收敛在唯一一处 defer，调用方只描述临界区内的状态迁移，
// 因而在临界区内增删分支、提前返回乃至 panic 时都不会漏解锁，也无需在各分支手写多次 Unlock。
package lockscope

import "sync"

// Do 在持有 mu 期间执行 fn，并通过 defer 保证任意返回路径（含 panic）都会解锁。
// fn 内严禁重入同一把锁或违背外层既定锁序；当 mu 保护内存热路径状态时，应避免在 fn 内阻塞 I/O 或向无缓冲通道发送，
// 专用于串行化落盘的锁（如 persistMu、renameMu）除外。
func Do(mu sync.Locker, fn func()) {
	mu.Lock()
	defer mu.Unlock()
	fn()
}
