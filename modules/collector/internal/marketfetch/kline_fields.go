package marketfetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

// errFieldUnsupported 表示写入目标选了一个附加字段，但这条管线的（市场, 品种）下没有来源（任务校验本应拦下，属于配置错误）。
var errFieldUnsupported = errors.New("这个市场与品种下没有提供该附加字段的来源")

// fieldAwaitReserve 是实时批次取附加字段时，在批次截止前留出的时间：取不到只判选了这些字段的目标失败，
// 其他目标仍有时间照常写入。
const fieldAwaitReserve = 2 * time.Second

// fieldFetch 是一个来源在这一项上要取的字段。
type fieldFetch struct {
	source marketdata.FieldSource
	// fields 是向来源取数的字段：选中的普通字段，加上派生字段要用的输入。
	fields []string
	// derived 是选中的派生字段（来源实现 FieldDeriver）：取完 K 线后逐根算出。
	derived []string
	// inputs 是只为推导而取、没被选中的字段：算完即丢，不写。
	inputs []string
}

// selected 返回这次取数里被写入目标选中的字段（不含只为推导而取的输入）：来源失败时记为失败的就是这些。
func (f fieldFetch) selected() []string {
	ids := make([]string, 0, len(f.fields)+len(f.derived))
	for _, id := range f.fields {
		if !slices.Contains(f.inputs, id) {
			ids = append(ids, id)
		}
	}
	return append(ids, f.derived...)
}

// fieldOutcome 是一项的附加字段取数结果：values 按 K 线开始时刻（Unix 纳秒）给出各字段的值；
// failed 是没取到的字段及原因（来源报错，或没有来源）。
type fieldOutcome struct {
	values map[int64]map[string]marketdata.FieldValue
	failed map[string]error
}

// selectedOutputFields 返回这一项在各个写入目标里显式选中的输出字段并集。
func selectedOutputFields(req Request, item domain.CollectionItem) map[string]struct{} {
	selected := map[string]struct{}{}
	add := func(fields []string) {
		for _, field := range fields {
			if field = strings.ToLower(strings.TrimSpace(field)); field != "" {
				selected[field] = struct{}{}
			}
		}
	}
	for _, target := range itemTargets(req, item) {
		add(targetOutputFields(item, target))
	}
	return selected
}

// wantedFields 把这一项选中的附加字段分到各自的来源；选了目录里登记的附加字段而这条管线没有来源的，记进 failed（配置错误）。
// 没选任何附加字段时不取数。
func (p *KlinePipeline) wantedFields(req Request, item domain.CollectionItem) (fetches []fieldFetch, failed map[string]error) {
	failed = map[string]error{}
	if len(p.Fields) == 0 && len(p.ExtraFieldIDs) == 0 {
		return nil, failed
	}
	selected := selectedOutputFields(req, item)
	remaining := maps.Clone(selected)
	for _, source := range p.Fields {
		deriver, _ := source.(marketdata.FieldDeriver)
		var fetch fieldFetch
		var inputs []string
		specs := source.FieldSpecs()
		publicIDs := make(map[string]struct{}, len(specs))
		for _, spec := range specs {
			id := strings.ToLower(strings.TrimSpace(spec.ID))
			if id != "" {
				publicIDs[id] = struct{}{}
			}
			if _, ok := remaining[id]; !ok {
				continue
			}
			delete(remaining, id)
			var from []string
			if deriver != nil {
				from = deriver.DerivedFrom(id)
			}
			if len(from) == 0 {
				fetch.fields = appendField(fetch.fields, id)
				continue
			}
			fetch.derived = append(fetch.derived, id)
			for _, input := range from {
				inputs = appendField(inputs, strings.ToLower(strings.TrimSpace(input)))
			}
		}
		for _, input := range inputs {
			// 非公开内部派生输入键（未登记在 FieldSpecs 中，如 __mark_close、__index_close）一律算完即丢，
			// 即使调用方绕过 RPC 写入了该键也不能落库；公开字段（如 float_shares）在被显式选中时保留。
			_, chosen := selected[input]
			_, isPublic := publicIDs[input]
			if !chosen || !isPublic {
				fetch.inputs = append(fetch.inputs, input)
			}
			fetch.fields = appendField(fetch.fields, input)
		}
		if len(fetch.fields) > 0 || len(fetch.derived) > 0 {
			fetch.source = source
			fetches = append(fetches, fetch)
		}
	}
	for _, id := range p.ExtraFieldIDs {
		id = strings.ToLower(strings.TrimSpace(id))
		if _, ok := remaining[id]; ok {
			failed[id] = errFieldUnsupported
		}
	}
	return fetches, failed
}

func appendField(fields []string, id string) []string {
	if id == "" || slices.Contains(fields, id) {
		return fields
	}
	return append(fields, id)
}

// fetchedFieldIDs 返回这一项取了数的附加字段：用来在行里认出这些列，没有显式选中它们的写入目标不写。
func fetchedFieldIDs(fetches []fieldFetch) map[string]marketdata.FieldValue {
	ids := map[string]marketdata.FieldValue{}
	for _, fetch := range fetches {
		for _, id := range fetch.selected() {
			ids[id] = marketdata.FieldValue{}
		}
	}
	return ids
}

// batchFieldLoads 是这一批里全市场数据来源取的那一份数据：键是来源 ID，值等这个来源取完。
type batchFieldLoads map[string]func()

// startBatchFields 给这一批用到的全市场数据来源（大盘资金流、货币供应量、行业分类、巨潮股票对照表）各起一个协程取一次，
// 各取数项等它取完再取自己的字段，不再由各来源自己加锁做“第一次用到时取、取完缓存”。
// subjects 是这一批的全部标的，由来源自己判断用不用得上、要不要请求（见 marketdata.BatchFieldSource.PrepareBatch）。
//
// 用的是批次的上下文，不是某一项的：某只标的 K 线失败、撤销自己的上下文时，不能把这一份全市场数据连带废掉。
//
// 取数失败不在这里判：来源把失败记在自己身上，由它的 FetchFields 在判过这只标的本来有没有值之后再报，
// 本来该留空的标的（例如北交所）不会被记成取数失败。
func startBatchFields(ctx context.Context, realtime bool, subjects []string, sources []marketdata.FieldSource) batchFieldLoads {
	loads := batchFieldLoads{}
	for _, source := range sources {
		batch, ok := source.(marketdata.BatchFieldSource)
		if !ok {
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			loadCtx, cancel := fieldFetchContext(ctx, realtime)
			defer cancel()
			batch.PrepareBatch(loadCtx, subjects)
		}()
		loads[source.Descriptor().ID] = func() { <-done }
	}
	return loads
}

// await 等这个来源的全市场数据取完；不是全市场数据来源时直接返回。
func (l batchFieldLoads) await(source marketdata.FieldSource) {
	if wait, ok := l[source.Descriptor().ID]; ok {
		wait()
	}
}

// itemSubjectIDs 返回这一批的全部标的，给全市场数据来源判断用不用得上。
func itemSubjectIDs(items []domain.CollectionItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.SubjectID)
	}
	return ids
}

// batchFieldSources 返回这一批会用到的附加字段来源（有取数项选了它提供的字段）。
func (p *KlinePipeline) batchFieldSources(req Request) []marketdata.FieldSource {
	var used []marketdata.FieldSource
	seen := map[string]struct{}{}
	for _, item := range req.Items {
		fetches, _ := p.wantedFields(req, item)
		for _, fetch := range fetches {
			id := fetch.source.Descriptor().ID
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			used = append(used, fetch.source)
		}
	}
	return used
}

// startFields 异步向各来源取 [req.Start, req.End) 内的附加字段，返回的函数等待并合并结果。
// 一个来源报错只影响它提供的字段。
func startFields(ctx context.Context, req marketdata.FieldRequest, fetches []fieldFetch, loads batchFieldLoads) func() fieldOutcome {
	type result struct {
		values map[time.Time]map[string]marketdata.FieldValue
		err    error
	}
	done := make([]chan result, len(fetches))
	for index, fetch := range fetches {
		done[index] = make(chan result, 1)
		request := req
		request.Fields = fetch.fields
		go func(fetch fieldFetch, out chan<- result) {
			loads.await(fetch.source)
			fetchCtx, cancel := fieldFetchContext(ctx, request.Realtime)
			defer cancel()
			values, err := fetch.source.FetchFields(fetchCtx, request)
			out <- result{values: values, err: err}
		}(fetch, done[index])
	}
	return func() fieldOutcome {
		outcome := fieldOutcome{values: map[int64]map[string]marketdata.FieldValue{}, failed: map[string]error{}}
		for index, fetch := range fetches {
			got := <-done[index]
			if got.err != nil {
				for _, id := range fetch.selected() {
					outcome.failed[id] = got.err
				}
				continue
			}
			for barStart, values := range got.values {
				key := barStart.UnixNano()
				for _, id := range fetch.fields {
					value, ok := values[id]
					if !ok {
						continue
					}
					if outcome.values[key] == nil {
						outcome.values[key] = map[string]marketdata.FieldValue{}
					}
					outcome.values[key][id] = value
				}
			}
		}
		return outcome
	}
}

// fieldFetchContext 给实时批次的附加字段取数设一个早于批次截止的上限：截止前 fieldAwaitReserve，剩余不足时取剩余的一半。
// 补采等批次不设上限。
func fieldFetchContext(ctx context.Context, realtime bool) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !realtime || !ok {
		return context.WithCancel(ctx)
	}
	remaining := time.Until(deadline)
	limit := remaining - fieldAwaitReserve
	if limit < remaining/2 {
		limit = remaining / 2
	}
	return context.WithTimeout(ctx, limit)
}

// deriveFields 逐根算出派生字段（例如换手率），再丢掉只为推导而取的输入；算不出的根这一列留空。
func deriveFields(bars []marketdata.NormalizedKline, values map[int64]map[string]marketdata.FieldValue, fetches []fieldFetch) {
	for _, fetch := range fetches {
		deriver, ok := fetch.source.(marketdata.FieldDeriver)
		if !ok {
			continue
		}
		for _, bar := range bars {
			key := bar.BarStart.UnixNano()
			for _, id := range fetch.derived {
				if value, ok := deriver.DeriveField(id, bar, values[key]); ok {
					if values[key] == nil {
						values[key] = map[string]marketdata.FieldValue{}
					}
					values[key][id] = value
				}
			}
		}
	}
	for _, fetch := range fetches {
		for _, barValues := range values {
			for _, id := range fetch.inputs {
				delete(barValues, id)
			}
		}
	}
}

// fillExtraFields 把取到的值填进每一根；来源没有值的根、字段留空，照常写行。
func fillExtraFields(bars []marketdata.NormalizedKline, values map[int64]map[string]marketdata.FieldValue) {
	for index := range bars {
		if extra := values[bars[index].BarStart.UnixNano()]; len(extra) > 0 {
			bars[index].Extra = extra
		}
	}
}

// klineSpan 返回一组 K 线覆盖的 [最早开盘, 最晚收盘)。
func klineSpan(bars []marketdata.NormalizedKline) (time.Time, time.Time) {
	var start, end time.Time
	for _, bar := range bars {
		if start.IsZero() || bar.BarStart.Before(start) {
			start = bar.BarStart
		}
		if bar.BarEnd.After(end) {
			end = bar.BarEnd
		}
	}
	return start, end
}

// extraFieldValues 把一根 K 线的附加字段转成行字段，按字段名排序（SCF、stream、补采写出的行要逐字节一致）。
func extraFieldValues(extra map[string]marketdata.FieldValue) []*storagepb.FieldValue {
	ids := make([]string, 0, len(extra))
	for id := range extra {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fields := make([]*storagepb.FieldValue, 0, len(ids))
	for _, id := range ids {
		if value := extra[id]; value.Type == marketdata.FieldTypeInt {
			fields = append(fields, intValue(id, value.Int))
		} else {
			fields = append(fields, doubleValue(id, value.Double))
		}
	}
	return fields
}

// failedField 返回 selected 里没取到的第一个附加字段（按字段名排序）及原因；都取到了返回空。
func failedField(selected []string, failed map[string]error) (string, error) {
	if len(failed) == 0 {
		return "", nil
	}
	var ids []string
	for _, field := range selected {
		if field = strings.ToLower(strings.TrimSpace(field)); failed[field] != nil {
			ids = append(ids, field)
		}
	}
	if len(ids) == 0 {
		return "", nil
	}
	sort.Strings(ids)
	return ids[0], failed[ids[0]]
}

// fieldFailure 是附加字段没取到时这一项的结果：可重试的 provider_error（没有来源时是不重试的配置错误）。
// 不能把这几根丢掉照常报成功，否则补采复查会把它们登记成缺失、之后不再补。
func fieldFailure(item domain.CollectionItem, fieldID string, cause error) domain.ItemResult {
	if errors.Is(cause, errFieldUnsupported) {
		return failureResult(item, domain.ItemOutcomeInvalid, fieldID, fmt.Errorf("附加字段 %s：%w", fieldID, cause))
	}
	return failureResult(item, domain.ItemOutcomeProviderError, fieldID, fmt.Errorf("附加字段 %s 取数失败：%w", fieldID, cause))
}

// selectedNoticeGroups 返回这一项携带的公告关键词分组（写入目标优先，其次取数项本身）。
// 同一空间最多只有一条任务带公告关键词，因此同一项下至多一个目标带非空分组。
func selectedNoticeGroups(req Request, item domain.CollectionItem) [][]string {
	for _, target := range itemTargets(req, item) {
		if len(target.NoticeGroups) > 0 {
			return domain.CloneNoticeGroups(target.NoticeGroups)
		}
	}
	return domain.CloneNoticeGroups(item.NoticeGroups)
}

// targetOutputFields 返回写入目标的输出字段：目标自己给出的优先，否则用取数项的。
func targetOutputFields(item domain.CollectionItem, target domain.WriteTarget) []string {
	if target.OutputFields != "" {
		var selected []string
		if json.Unmarshal([]byte(target.OutputFields), &selected) == nil {
			return selected
		}
	}
	return item.OutputFields
}
