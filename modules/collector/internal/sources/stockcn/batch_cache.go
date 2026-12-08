package stockcn

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

// 全市场一份的来源（大盘资金流、申万行业分类）用：补历史时一个批次只有一只股票，
// 取成功的结果要在函数实例内跨批次复用，取不到时要在实例内多试几次。

// DefaultRetryDelay 是没拿到响应时重试的间隔。
const DefaultRetryDelay = 2 * time.Second

// BatchCache 在同一进程的多个批次之间复用取成功的数据；失败不缓存。存进来的数据之后只读。
type BatchCache[T any] struct {
	ttl       time.Duration
	mu        sync.Mutex
	value     T
	fetchedAt time.Time
}

// NewBatchCache 构造缓存，超过 ttl 的数据视为没有。
func NewBatchCache[T any](ttl time.Duration) *BatchCache[T] {
	return &BatchCache[T]{ttl: ttl}
}

// Load 返回未过期的数据。
func (c *BatchCache[T]) Load() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fetchedAt.IsZero() || time.Since(c.fetchedAt) > c.ttl {
		var zero T
		return zero, false
	}
	return c.value, true
}

// Store 记下刚取到的数据。
func (c *BatchCache[T]) Store(value T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value, c.fetchedAt = value, time.Now()
}

// GetRetry 与 Get 相同，但连接被断开、超时、握手失败这类没拿到响应的失败会隔一会儿重试，
// 最多尝试的次数与熔断阈值一致；对方明确回了状态码或限流的不重试。
func (h *FieldHTTP) GetRetry(ctx context.Context, rawURL string, delay time.Duration) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		body, err := h.Get(ctx, rawURL)
		if err == nil {
			return body, nil
		}
		if _, answered := marketdata.HTTPStatus(err); answered || errors.Is(err, marketdata.ErrRateLimited) || attempt >= breakerAttemptsPerLeg {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
}
