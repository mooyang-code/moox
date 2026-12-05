package query

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// FacetFields 是 Facets 统计的字段（执行计划 B.4）。
var FacetFields = []string{logsql.FieldComponent, logsql.FieldHost, storage.ColLevel, storage.ColCaller, storage.ColEvent}

// FacetLimit 是每个字段返回的取值个数。
const FacetLimit = 10

// FacetValue 是一个取值与条数。
type FacetValue struct {
	Value string
	Hits  uint64
}

// Facet 是一个字段的常见取值：条数多的在前，条数相同按取值升序；空值不算。
type Facet struct {
	Field  string
	Values []FacetValue
}

// Facets 是各字段的常见取值。
type Facets struct {
	Facets []Facet
	LogsQL string
	Stats  storage.ScanStats
}

// Facets 按同一组条件（同 Hits）统计 component、host、level、caller、event 各自出现最多的 10 个取值与条数，一次扫描完成。
func (e *Engine) Facets(ctx context.Context, start, end int64, f Filter, logsqlText string) (Facets, error) {
	if logsqlText != "" && !isZeroFilter(f) {
		return Facets{}, fmt.Errorf("%w：结构化条件与 LogsQL 只能二选一", ErrInvalid)
	}
	c, ctx, finish, err := e.prepare(ctx, "facets", start, end, condition{filter: f, logsql: logsqlText})
	if err != nil {
		return Facets{}, err
	}
	if finish != nil {
		defer finish(nil)
	}
	out := Facets{LogsQL: c.text}
	counts := make([]map[string]uint64, len(FacetFields))
	for i := range counts {
		counts[i] = map[string]uint64{}
	}
	if !c.empty() {
		err = finish(e.facets(ctx, c, counts, &out))
		if err != nil {
			return Facets{}, err
		}
	}
	for i, field := range FacetFields {
		out.Facets = append(out.Facets, Facet{Field: field, Values: topValues(counts[i])})
	}
	return out, nil
}

func (e *Engine) facets(ctx context.Context, c *compiled, counts []map[string]uint64, out *Facets) error {
	columns := c.columns([]string{storage.ColLevel, storage.ColCaller, storage.ColEvent})
	var memory int64
	var failure error
	var r blockRow
	for _, span := range days(c.start, c.end, true) {
		scan := c.scanRequest(span[0], span[1])
		scan.Columns = columns
		st, err := e.store.Scan(ctx, scan, func(b *storage.BlockRows, i int) bool {
			if r.set(b, i); !c.tree.Match(&r) {
				return true
			}
			for j, field := range FacetFields {
				v := r.Value(field)
				if v == "" {
					continue
				}
				m := counts[j]
				if n, ok := m[v]; ok {
					m[v] = n + 1
					continue
				}
				// 新取值要复制：块解码出的字符串共用整列的内存。
				m[strings.Clone(v)] = 1
				if memory += int64(len(v)) + 64; memory > e.opts.MemoryBytes {
					failure = ErrTooLarge
					return false
				}
			}
			return true
		})
		addStats(&out.Stats, st)
		if err := firstErr(err, failure, ctx.Err()); err != nil {
			return err
		}
	}
	return nil
}

func topValues(m map[string]uint64) []FacetValue {
	values := make([]FacetValue, 0, len(m))
	for v, n := range m {
		values = append(values, FacetValue{Value: v, Hits: n})
	}
	slices.SortFunc(values, func(a, b FacetValue) int {
		if c := cmp.Compare(b.Hits, a.Hits); c != 0 {
			return c
		}
		return strings.Compare(a.Value, b.Value)
	})
	return values[:min(len(values), FacetLimit)]
}
