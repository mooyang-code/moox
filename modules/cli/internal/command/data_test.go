package command

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/testfixture"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestDefaultAndRequiredFlagValue(t *testing.T) {
	assert.Equal(t, "default", defaultFlag("", "default"))
	assert.Equal(t, "custom", defaultFlag("custom", "default"))
	_, err := requiredFlagValue(" ", "--dataset")
	require.Error(t, err)
	value, err := requiredFlagValue(" dataset-a ", "--dataset")
	require.NoError(t, err)
	assert.Equal(t, "dataset-a", value)
}

// data rows export 没有默认空间：漏写 --space-id 时先报错，不连网关。
func TestDataRowsExportRequiresSpaceID(t *testing.T) {
	oldSpaceID, oldDatasetID := dataSpaceID, dataDatasetID
	t.Cleanup(func() { dataSpaceID, dataDatasetID = oldSpaceID, oldDatasetID })
	dataSpaceID, dataDatasetID = " ", "dataset_a"
	require.Empty(t, dataRowsExportCmd.Flags().Lookup("space-id").DefValue)
	err := dataRowsExportCmd.RunE(dataRowsExportCmd, nil)
	require.ErrorContains(t, err, "必须指定 --space-id")
}

func TestTimeSeriesSelectorSeriesTagPresence(t *testing.T) {
	oldSubjectID, oldFreq, oldSeriesTag := dataSubjectID, dataFreq, dataSeriesTag
	t.Cleanup(func() {
		dataSubjectID, dataFreq, dataSeriesTag = oldSubjectID, oldFreq, oldSeriesTag
	})
	dataSubjectID, dataFreq, dataSeriesTag = "BTC-USDT", "1h", ""
	all := timeSeriesSelectorForExport(false)
	require.Nil(t, all.SeriesTag)

	defaultSeries := timeSeriesSelectorForExport(true)
	require.NotNil(t, defaultSeries.SeriesTag)
	assert.Equal(t, "", defaultSeries.GetSeriesTag())

	dataSeriesTag = "venue:binance"
	exact := timeSeriesSelectorForExport(true)
	require.NotNil(t, exact.SeriesTag)
	assert.Equal(t, "venue:binance", exact.GetSeriesTag())
}

func TestWriteRowsExport(t *testing.T) {
	rsp := &pb.ReadTimeSeriesRowsRsp{Rows: []*pb.Row{{Key: &pb.RowKey{DatasetId: "d1"}}}}
	var buf bytes.Buffer
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := writeRowsExport(rsp, "", "http://storage", "d1", "s1")
	w.Close()
	os.Stdout = old
	io.Copy(&buf, r)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "dataset_id")
	path := filepath.Join(t.TempDir(), "rows.json")
	require.NoError(t, writeRowsExport(rsp, path, "http://storage", "d1", "s1"))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "dataset_id")
}

func TestPostStorageRawAndRetInfo(t *testing.T) {
	server := &testfixture.HandlerGateway{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/"+accessServiceName+"/ReadTimeSeriesRows", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		body, _ := protojson.Marshal(&pb.ReadTimeSeriesRowsRsp{
			RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS},
		})
		w.Write(body)
	})}
	defer server.Close()
	rsp := &pb.ReadTimeSeriesRowsRsp{}
	err := postStorage(context.Background(), server, accessServiceName, "ReadTimeSeriesRows", &pb.ReadTimeSeriesRowsReq{}, rsp)
	require.NoError(t, err)
	assert.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
}

func TestCheckStorageRetInfoRejectsFailure(t *testing.T) {
	err := checkStorageRetInfo("PrimaryStore", "Write", &pb.ReadTimeSeriesRowsRsp{
		RetInfo: &pb.RetInfo{Code: pb.ErrorCode_INNER_ERR, Msg: "boom"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestResponseRetInfo(t *testing.T) {
	ret, ok := responseRetInfo(&pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}})
	assert.True(t, ok)
	assert.Equal(t, pb.ErrorCode_SUCCESS, ret.GetCode())
	_, ok = responseRetInfo(&pb.ReadTimeSeriesRowsReq{})
	assert.False(t, ok)
}

func TestExportRowsRemotePropagatesGatewayError(t *testing.T) {
	server := &testfixture.HandlerGateway{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("fail"))
	})}
	defer server.Close()
	_, err := exportRowsPaged(context.Background(), server, &pb.ReadTimeSeriesRowsReq{}, 10)
	require.Error(t, err)
}

func TestPostStorageRawRequiresGateway(t *testing.T) {
	err := postStorageRaw(context.Background(), nil, accessServiceName, "Read", &pb.ReadTimeSeriesRowsReq{}, &pb.ReadTimeSeriesRowsRsp{})
	require.Error(t, err)
}

func TestCheckStorageRetInfoMissingRetInfo(t *testing.T) {
	err := checkStorageRetInfo(accessServiceName, "Read", &pb.ReadTimeSeriesRowsRsp{RetInfo: nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing ret_info")
}

func TestPostStorageWrapsRetInfoError(t *testing.T) {
	server := &testfixture.HandlerGateway{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := protojson.Marshal(&pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_INVALID_PARAM, Msg: "bad"}})
		w.Write(body)
	})}
	defer server.Close()
	err := postStorage(context.Background(), server, accessServiceName, "Read", &pb.ReadTimeSeriesRowsReq{}, &pb.ReadTimeSeriesRowsRsp{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad")
}
