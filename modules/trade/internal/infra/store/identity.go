package store

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func escapeLike(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

type tradingAccountIdentity struct {
	Exchange      string
	Markets       []string
	Environment   string
	ExecutionMode string
}

// resolveMarket 校验或推导订单、持仓的市场：必须是账户已开通的市场；没写市场时，只有单市场账户才能推导。
func (i tradingAccountIdentity) resolveMarket(market *string, label string) error {
	if *market == "" {
		if len(i.Markets) != 1 {
			return fmt.Errorf("%w: 账户开通了多个市场，%s必须指定市场", ErrInvalidRecord, label)
		}
		*market = i.Markets[0]
		return nil
	}
	if !slices.Contains(i.Markets, *market) {
		return fmt.Errorf("%w: 账户没有开通市场 %s（已开通 %v）", ErrInvalidRecord, *market, i.Markets)
	}
	return nil
}

// accountIdentity 返回账户的交易所、已开通市场和行情环境。账户创建后这些不变，按账户缓存。
func (tx *Tx) accountIdentity(spaceID string, tradingAccountID string) (tradingAccountIdentity, error) {
	if tx.store == nil || tx.accountsWritten {
		return tx.loadAccountIdentity(spaceID, tradingAccountID)
	}
	return tx.store.identities.Get(accountKey{spaceID, tradingAccountID}, func() (tradingAccountIdentity, error) {
		return tx.loadAccountIdentity(spaceID, tradingAccountID)
	})
}

func (tx *Tx) loadAccountIdentity(spaceID string, tradingAccountID string) (tradingAccountIdentity, error) {
	var row struct {
		Exchange      string `gorm:"column:c_exchange"`
		Markets       string `gorm:"column:c_markets"`
		Environment   string `gorm:"column:c_environment"`
		ExecutionMode string `gorm:"column:c_execution_mode"`
	}
	result := tx.db.Raw(queryAccountIdentity, spaceID, tradingAccountID).Scan(&row)
	if result.Error != nil {
		return tradingAccountIdentity{}, result.Error
	}
	if result.RowsAffected != 1 {
		return tradingAccountIdentity{}, fmt.Errorf("%w: Exchange account identity", ErrInvalidRecord)
	}
	markets, err := decodeMarkets(row.Markets)
	if err != nil {
		return tradingAccountIdentity{}, err
	}
	identity := tradingAccountIdentity{
		Exchange: row.Exchange, Markets: markets, Environment: row.Environment, ExecutionMode: row.ExecutionMode,
	}
	if identity.ExecutionMode == "PAPER" {
		identity.Environment = "PRODUCTION"
	}
	if identity.Environment == "" {
		return tradingAccountIdentity{}, fmt.Errorf("%w: missing account environment", ErrInvalidRecord)
	}
	// identity is normalized to the market-data environment for instrument lookup.
	return identity, nil
}

func validateOrDeriveIdentity(actual *string, expected string, label string) error {
	if *actual == "" {
		*actual = expected
		return nil
	}
	if *actual != expected {
		return fmt.Errorf("%w: contradictory %s", ErrInvalidRecord, label)
	}
	return nil
}

func decimalGreater(left string, right string) bool {
	leftValue, _ := shared.ParseDecimal(left)
	rightValue, _ := shared.ParseDecimal(right)
	return leftValue.Cmp(rightValue) > 0
}

// sameDecimalText 比较两个十进制文本的数值，忽略 0.10 和 0.1 这类写法差异。
func sameDecimalText(left, right string) bool {
	if left == right {
		return true
	}
	a, errA := shared.ParseDecimal(left)
	b, errB := shared.ParseDecimal(right)
	return errA == nil && errB == nil && a.Cmp(b) == 0
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	queryAccountIdentity = `SELECT c_exchange, c_markets, c_live_environment AS c_environment, c_execution_mode
		FROM t_trading_accounts
		WHERE c_space_id = ? AND c_trading_account_id = ?`
)
