// 本文件实现独立的单来源认证防爆破限流器 rateLimiter，
// 负责滑动窗口失败计数、超限拒绝与过期桶缩容回收（由外层锁同步并发访问）。
package mobile

import (
	"maps"
	"time"
)

// rateBucket 记录单个客户端来源在当前时间窗口内的连续认证失败次数。
type rateBucket struct {
	// failures 为当前窗口内累计失败次数。
	failures int
	// windowStart 为当前限流窗口起始时间戳。
	windowStart time.Time
}

// rateLimiter 封装按来源键隔离的认证失败计数表与过期缩容回收逻辑。
type rateLimiter struct {
	// buckets 以来源标识为键保存滑动窗口失败计数。
	buckets map[string]rateBucket
}

// newRateLimiter 创建初始化后的单来源防爆破限流器。
func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		buckets: make(map[string]rateBucket),
	}
}

// check 检查指定来源是否处于认证失败冷却期，超限时返回 ErrRateLimited。
func (l *rateLimiter) check(rateKey string, now time.Time) error {
	bucket, ok := l.buckets[rateKey]
	if !ok {
		return nil
	}
	if now.Sub(bucket.windowStart) >= rateWindow {
		delete(l.buckets, rateKey)
		return nil
	}
	if bucket.failures >= maxAuthFailures {
		return ErrRateLimited
	}
	return nil
}

// recordFailure 累加指定来源在当前窗口内的认证失败次数。
func (l *rateLimiter) recordFailure(rateKey string, now time.Time) {
	bucket, ok := l.buckets[rateKey]
	if !ok || now.Sub(bucket.windowStart) >= rateWindow {
		l.buckets[rateKey] = rateBucket{
			failures:    1,
			windowStart: now,
		}
		return
	}
	bucket.failures++
	l.buckets[rateKey] = bucket
}

// reset 在认证成功后清空指定来源的失败计数记录。
func (l *rateLimiter) reset(rateKey string) {
	delete(l.buckets, rateKey)
}

// prune 清理已超过冷却窗口的限流桶，并在规模缩减过半时重建映射交还底层内存。
func (l *rateLimiter) prune(now time.Time) {
	if len(l.buckets) == 0 {
		return
	}
	orig := len(l.buckets)
	for k, bucket := range l.buckets {
		if now.Sub(bucket.windowStart) >= rateWindow {
			delete(l.buckets, k)
		}
	}
	if orig >= mapRebuildThreshold && len(l.buckets)*2 <= orig {
		rebuilt := make(map[string]rateBucket, len(l.buckets))
		maps.Copy(rebuilt, l.buckets)
		l.buckets = rebuilt
	}
}
