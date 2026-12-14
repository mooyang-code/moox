//go:build cgo

package e2e

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	primarystore "github.com/mooyang-code/moox/modules/storage/internal/service/primarystore"
	viewservice "github.com/mooyang-code/moox/modules/storage/internal/service/view"
	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/jetstream/testkit"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"trpc.group/trpc-go/trpc-go/client"
)

type primaryFieldReader struct {
	service *primarystore.Service
}

func (r primaryFieldReader) ReadRows(ctx context.Context, req *pb.PrimaryReadRowsReq, _ ...client.Option) (*pb.PrimaryReadRowsRsp, error) {
	return r.service.ReadRows(ctx, req)
}

func (r primaryFieldReader) ReadTimeSeriesRows(ctx context.Context, req *pb.ReadTimeSeriesRowsReq, _ ...client.Option) (*pb.ReadTimeSeriesRowsRsp, error) {
	return r.service.ReadTimeSeriesRows(ctx, req)
}

func (r primaryFieldReader) ReadDatasetChanges(ctx context.Context, req *pb.ReadDatasetChangesReq, _ ...client.Option) (*pb.ReadDatasetChangesRsp, error) {
	return r.service.ReadDatasetChanges(ctx, req)
}

func TestSeriesTagPrimaryEventActiveViewAndBackfillFlow(t *testing.T) {
	ctx := context.Background()
	store, err := pebble.Open(pebble.Options{Path: filepath.Join(t.TempDir(), "node-a")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	datasets := newTestDatasetCache(t,
		[]*pb.Dataset{{SpaceId: "quant", DatasetId: "prices", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m", Status: "active"}},
		[]*pb.DatasetColumn{
			{SpaceId: "quant", DatasetId: "prices", ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
			{SpaceId: "quant", DatasetId: "prices", ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
		},
	)
	primary, err := primarystore.New(primarystore.Options{Datasets: datasets, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	tags := []string{"", "venue:binance", "venue:okx"}
	closes := []float64{100, 101, 102}
	keys := make([]*pb.RowKey, 0, len(tags))
	writes := make([]*pb.Row, 0, len(tags))
	for i, tag := range tags {
		key := seriesTagKey(tag)
		keys = append(keys, key)
		writes = append(writes, &pb.Row{Key: key, Fields: []*pb.FieldValue{
			doubleField("close", closes[i]),
			doubleField("volume", float64(10+i)),
		}})
	}
	if rsp, err := primary.UpsertFields(ctx, fillDataset(&pb.PrimaryUpsertFieldsReq{Rows: writes})); err != nil || rsp.GetRetInfo().GetCode() != pb.ErrorCode_SUCCESS || len(rsp.GetKeys()) != 3 {
		t.Fatalf("primary write: rsp=%v err=%v", rsp, err)
	}
	read, err := primary.ReadRows(ctx, &pb.PrimaryReadRowsReq{Keys: keys, ColumnNames: []string{"close", "volume"}})
	if err != nil || read.GetRetInfo().GetCode() != pb.ErrorCode_SUCCESS || len(read.GetRows()) != 3 {
		t.Fatalf("primary read: rsp=%v err=%v", read, err)
	}
	assertSeriesTagRows(t, read.GetRows(), tags, closes)

	// 行写入只记行条目，不产生待转发的完成事件。
	if page, err := store.ReadMarkerChanges(ctx, 0, 100); err != nil || len(page.Markers) != 0 {
		t.Fatalf("完成标记条目=%v err=%v", page.Markers, err)
	}
	registry, err := events.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}

	viewRoot := filepath.Join(t.TempDir(), "view")
	columns := []*viewindex.Column{
		{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
		{ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
	}
	prebuildViewIndex(t, ctx, viewRoot, viewindex.ViewIndexSchema{SpaceID: "quant", DatasetID: "prices", DatasetCreatedAt: followEnvDatasetCreatedAt, ViewVersion: 1, Engine: "duckdb", SchemaHash: "schema-1", Columns: columns}, nil)
	view, err := viewservice.New(viewRoot)
	if err != nil {
		t.Fatal(err)
	}
	view.SetPrimaryReader(primaryFieldReader{service: primary})
	attachPrebuiltView(t, view, "quant", "prices", columns)

	const (
		eventUsername = "storage-e2e"
		eventPassword = "storage-e2e-password"
	)
	storeDir := t.TempDir()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: storeDir,
		Username: eventUsername, Password: eventPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { testkit.ShutdownServer(server, storeDir) })
	if !server.ReadyForConnections(10 * time.Second) {
		t.Fatal("embedded authenticated NATS did not start")
	}
	if unauthenticated, err := nats.Connect(server.ClientURL(), nats.Timeout(time.Second)); err == nil {
		unauthenticated.Close()
		t.Fatal("embedded NATS unexpectedly accepted an unauthenticated client")
	}
	nc, err := nats.Connect(server.ClientURL(), nats.UserInfo(eventUsername, eventPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	const storageSubject = "moox.event.storage.>"
	if _, err := js.AddStream(&nats.StreamConfig{
		Name: "MOOX_STORAGE", Subjects: []string{storageSubject}, Storage: nats.MemoryStorage,
	}); err != nil {
		t.Fatal(err)
	}
	eventClient, err := jetstream.Connect(ctx, jetstream.Config{
		URLs: []string{server.ClientURL()}, Name: "storage-series-tag-e2e",
		Username: eventUsername, Password: eventPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eventClient.Close()
	publisher, err := events.NewPublisher(eventClient, registry)
	if err != nil {
		t.Fatal(err)
	}
	// 索引没有跟随进度：跟随器先重建（读存量），之后跟随变更日志应用新的写入。
	stopFollowing, err := view.StartFollowing(ctx, viewservice.FollowOptions{Changes: primaryFieldReader{service: primary}, Range: primaryFieldReader{service: primary}, Publisher: publisher, Wait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer stopFollowing()
	waitForSelectorStates(t, ctx, view, closes)

	patch := &pb.Row{Key: keys[1], Fields: []*pb.FieldValue{doubleField("close", 111)}}
	if rsp, err := primary.UpsertFields(ctx, fillDataset(&pb.PrimaryUpsertFieldsReq{Rows: []*pb.Row{patch}})); err != nil || rsp.GetRetInfo().GetCode() != pb.ErrorCode_SUCCESS {
		t.Fatalf("field patch: rsp=%v err=%v", rsp, err)
	}
	closes[1] = 111
	waitForSelectorStates(t, ctx, view, closes)
}

func waitForSelectorStates(t *testing.T, ctx context.Context, view *viewservice.Service, closes []float64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rsp, err := view.QueryTimeSeriesRows(ctx, &pb.QueryTimeSeriesRowsReq{
			SpaceId: "quant", DatasetId: "prices",
			Selectors: []*pb.TimeSeriesSelector{{
				SubjectId: "BTC-USDT", Frequency: "1m",
			}},
			TimeRange: &pb.TimeRange{
				StartTime: "2026-07-20T00:00:00Z",
				EndTime:   "2026-07-20T00:01:00Z",
			},
			ColumnNames: []string{"close", "volume"},
			Page:        &pb.Page{Page: 1, Size: 10},
		})
		if err == nil && rsp.GetRetInfo().GetCode() == pb.ErrorCode_SUCCESS && len(rsp.GetRows()) == len(closes) {
			matches := true
			for i, row := range rsp.GetRows() {
				if len(row.GetFields()) == 0 || row.GetFields()[0].GetValue().GetDoubleValue() != closes[i] {
					matches = false
					break
				}
			}
			if matches {
				assertSelectorStates(t, ctx, view, closes)
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("写入没有在 View 的活动索引里变得可查")
}

func seriesTagKey(tag string) *pb.RowKey {
	return &pb.RowKey{SpaceId: "quant", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
		SubjectId: "BTC-USDT", Frequency: "1m", DataTime: "2026-07-20T00:00:00Z", SeriesTag: tag,
	}}}
}

func doubleField(id string, value float64) *pb.FieldValue {
	return &pb.FieldValue{FieldId: id, Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: value}}}
}

func assertSeriesTagRows(t *testing.T, rows []*pb.Row, tags []string, closes []float64) {
	t.Helper()
	if len(rows) != len(tags) {
		t.Fatalf("row count=%d want=%d", len(rows), len(tags))
	}
	for i, row := range rows {
		if row.GetKey().GetTimeSeries().GetSeriesTag() != tags[i] {
			t.Fatalf("row %d series_tag=%q want=%q", i, row.GetKey().GetTimeSeries().GetSeriesTag(), tags[i])
		}
		if len(row.GetFields()) == 0 || row.GetFields()[0].GetValue().GetDoubleValue() != closes[i] {
			t.Fatalf("row %d fields=%v want close=%v", i, row.GetFields(), closes[i])
		}
	}
}

func assertSelectorStates(t *testing.T, ctx context.Context, view *viewservice.Service, closes []float64) {
	t.Helper()
	query := func(selector *pb.TimeSeriesSelector) []*pb.Row {
		t.Helper()
		rsp, err := view.QueryTimeSeriesRows(ctx, &pb.QueryTimeSeriesRowsReq{
			SpaceId: "quant", DatasetId: "prices",
			Selectors:   []*pb.TimeSeriesSelector{selector},
			TimeRange:   &pb.TimeRange{StartTime: "2026-07-20T00:00:00Z", EndTime: "2026-07-20T00:01:00Z"},
			ColumnNames: []string{"close", "volume"},
			Page:        &pb.Page{Page: 1, Size: 10},
		})
		if err != nil || rsp.GetRetInfo().GetCode() != pb.ErrorCode_SUCCESS {
			t.Fatalf("view query: rsp=%v err=%v", rsp, err)
		}
		return rsp.GetRows()
	}
	base := &pb.TimeSeriesSelector{SubjectId: "BTC-USDT", Frequency: "1m"}
	all := query(base)
	if len(all) != 3 {
		t.Fatalf("unset selector rows=%v", all)
	}
	for i, tag := range []string{"", "venue:binance", "venue:okx"} {
		if all[i].GetKey().GetTimeSeries().GetSeriesTag() != tag || all[i].GetFields()[0].GetValue().GetDoubleValue() != closes[i] {
			t.Fatalf("stable row %d=%v", i, all[i])
		}
	}
	if len(all[1].GetFields()) != 2 || all[1].GetFields()[1].GetValue().GetDoubleValue() != 11 {
		t.Fatalf("field patch replaced untouched volume: %v", all[1])
	}
	empty := ""
	defaultRows := query(&pb.TimeSeriesSelector{SubjectId: "BTC-USDT", Frequency: "1m", SeriesTag: &empty})
	if len(defaultRows) != 1 || defaultRows[0].GetKey().GetTimeSeries().GetSeriesTag() != "" {
		t.Fatalf("explicit empty selector rows=%v", defaultRows)
	}
	okx := "venue:okx"
	okxRows := query(&pb.TimeSeriesSelector{SubjectId: "BTC-USDT", Frequency: "1m", SeriesTag: &okx})
	if len(okxRows) != 1 || okxRows[0].GetKey().GetTimeSeries().GetSeriesTag() != okx {
		t.Fatalf("exact selector rows=%v", okxRows)
	}
}
