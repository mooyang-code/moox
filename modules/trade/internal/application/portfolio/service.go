// Package portfolio 提供组合标签管理、跨账户净敞口汇总以及加密货币盈亏贡献与持仓复盘服务。
package portfolio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	gonanoid "github.com/matoous/go-nanoid/v2"
	"github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

const (
	// DefaultDrawdownWarningThreshold 是默认回撤警告阈值（15%）。
	DefaultDrawdownWarningThreshold = 0.15
	// DefaultConcentrationWarningThreshold 是默认单标的集中度警告阈值（30%）。
	DefaultConcentrationWarningThreshold = 0.30
)

// ErrServiceConfig 表示组合管理服务缺少必要依赖。
var ErrServiceConfig = errors.New("组合管理服务未配置")

// PositionLister 抽象现有持仓查询服务（默认由 *position.Query 实现）。
type PositionLister interface {
	List(ctx context.Context, req position.ListRequest) ([]position.Position, error)
}

// Service 提供组合标签 CRUD、成员同质绑定、跨账户净敞口汇总与加密货币盈亏贡献/持仓复盘查询。
type Service struct {
	Store                         *store.Store
	Positions                     PositionLister
	Klines                        exchange.PublicKlineClient
	DrawdownWarningThreshold      float64
	ConcentrationWarningThreshold float64
	NewID                         func() string
	Now                           func() time.Time
}

func (s *Service) positionLister() PositionLister {
	if s != nil && s.Positions != nil {
		return s.Positions
	}
	if s == nil || s.Store == nil {
		return nil
	}
	return &position.Query{Store: s.Store}
}

func (s *Service) concentrationThreshold() float64 {
	if s != nil && !math.IsNaN(s.ConcentrationWarningThreshold) && !math.IsInf(s.ConcentrationWarningThreshold, 0) &&
		s.ConcentrationWarningThreshold > 0 && s.ConcentrationWarningThreshold <= 10 {
		return s.ConcentrationWarningThreshold
	}
	return DefaultConcentrationWarningThreshold
}

func (s *Service) drawdownThreshold() float64 {
	if s != nil && !math.IsNaN(s.DrawdownWarningThreshold) && !math.IsInf(s.DrawdownWarningThreshold, 0) &&
		s.DrawdownWarningThreshold > 0 && s.DrawdownWarningThreshold <= 1 {
		return s.DrawdownWarningThreshold
	}
	return DefaultDrawdownWarningThreshold
}

// DrawdownThreshold 返回生效的全局回撤警告阈值（供每日简报等复用）。
func (s *Service) DrawdownThreshold() float64 {
	return s.drawdownThreshold()
}

// ConcentrationThreshold 返回生效的全局集中度警告阈值（供每日简报等复用）。
func (s *Service) ConcentrationThreshold() float64 {
	return s.concentrationThreshold()
}

func (s *Service) newID() (string, error) {
	if s != nil && s.NewID != nil {
		id := s.NewID()
		if id == "" {
			return "", fmt.Errorf("%w: 生成标签 ID 为空", ErrServiceConfig)
		}
		return id, nil
	}
	return gonanoid.New()
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
