package command

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type exitCodeError struct{ code int }

func (e exitCodeError) Error() string { return "退出码错误" }
func (e exitCodeError) ExitCode() int { return e.code }

// 每条命令一个追踪号：命令拿到的上下文带着它；出错时标准错误先是错误，再是“追踪号：…”，退出码照旧。
func TestExecutePrintsTraceIDOnError(t *testing.T) {
	var seen string
	newRoot := func(err error) *cobra.Command {
		root := &cobra.Command{Use: "moox-cli", SilenceErrors: true, SilenceUsage: true}
		root.AddCommand(&cobra.Command{Use: "fail", RunE: func(cmd *cobra.Command, _ []string) error {
			seen = tracecontext.FromContext(cmd.Context())
			return err
		}})
		root.SetArgs([]string{"fail"})
		return root
	}

	var stderr bytes.Buffer
	require.Equal(t, 1, execute(newRoot(errors.New("调用失败")), &stderr))
	require.Regexp(t, `^[0-9a-f]{16}$`, seen)
	require.Equal(t, "调用失败\n追踪号："+seen+"\n", stderr.String())

	stderr.Reset()
	require.Equal(t, 3, execute(newRoot(exitCodeError{code: 3}), &stderr))
	require.True(t, strings.HasSuffix(stderr.String(), "追踪号："+seen+"\n"), stderr.String())

	stderr.Reset()
	require.Equal(t, 0, execute(newRoot(nil), &stderr))
	require.Empty(t, stderr.String(), "成功时不打印追踪号")
}

func TestGetFullVersionInfoDefaultsToDev(t *testing.T) {
	old := Version
	Version = ""
	t.Cleanup(func() { Version = old })
	assert.Equal(t, "moox CLI dev", GetFullVersionInfo())
}

func TestBuildMetadataImportCallsFromSeed(t *testing.T) {
	seed := metadataSeed{
		Spaces: []seedSpace{{SpaceID: "crypto", Name: "Crypto", seedCommon: seedCommon{Status: "active"}}},
		DataSources: []seedDataSource{{
			SpaceID: "crypto", DataSourceID: "binance", Name: "Binance",
			seedCommon: seedCommon{Status: "active"},
		}},
		Datasets: []seedDataset{{
			SpaceID: "crypto", DatasetID: "spot_kline", DataSourceID: "binance",
			Name: "Spot Kline", DataKind: "TIME_SERIES", Freq: "1m",
		}},
	}
	calls, err := buildMetadataImportCalls(seed)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(calls), 3)
	assert.Equal(t, "spaces", calls[0].Resource)
	assert.Equal(t, "CreateSpace", calls[0].Method)
}

// 种子里的标签按种子导入提交，Storage 才会保留 builtin。
func TestBuildMetadataImportCallsMarksTagsAsSeed(t *testing.T) {
	seed := metadataSeed{Tags: []seedTag{{SpaceID: "stockcn", TagID: "cn_hs300", TagName: "沪深300", Mode: "auto", Builtin: true}}}
	calls, err := buildMetadataImportCalls(seed)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	req, ok := calls[0].Request.(*pb.UpsertTagReq)
	require.True(t, ok)
	assert.True(t, req.GetSeed())
	assert.True(t, req.GetTag().GetBuiltin())
}

func TestLoadMetadataSeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.yaml")
	content := "spaces:\n  - space_id: crypto\n    name: Crypto\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	seed, err := loadMetadataSeed(path)
	require.NoError(t, err)
	require.Len(t, seed.Spaces, 1)
	assert.Equal(t, "crypto", seed.Spaces[0].SpaceID)
}

func TestMetadataNotFound(t *testing.T) {
	assert.True(t, metadataNotFound(&pb.RetInfo{Code: pb.ErrorCode_DATASET_NOT_FOUND}))
	assert.True(t, metadataNotFound(&pb.RetInfo{Code: pb.ErrorCode_INVALID_PARAM, Msg: "dataset not found"}))
	assert.False(t, metadataNotFound(&pb.RetInfo{Code: pb.ErrorCode_SUCCESS}))
}

func TestCountMetadataCalls(t *testing.T) {
	calls := []metadataImportCall{{Resource: "spaces"}, {Resource: "spaces"}, {Resource: "datasets"}}
	got := countMetadataCalls(calls)
	assert.Equal(t, 2, got["spaces"])
	assert.Equal(t, 1, got["datasets"])
}

func TestMetadataContractsEqual(t *testing.T) {
	a := &pb.Space{SpaceId: "crypto", Name: "Crypto", Status: "active"}
	b := &pb.Space{SpaceId: "crypto", Name: "Crypto", Status: "active"}
	assert.True(t, metadataContractsEqual("spaces", a, b))
	b.Name = "Other"
	assert.False(t, metadataContractsEqual("spaces", a, b))
}

func TestApplyProbeResultForSpace(t *testing.T) {
	space := &pb.Space{SpaceId: "crypto", Name: "Crypto"}
	probe := &metadataExistsProbe{
		Response: &pb.GetSpaceRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}, Space: space},
	}
	ok, actual := applyProbeResult("spaces", probe, &pb.CreateSpaceReq{Space: space})
	assert.True(t, ok)
	assert.Equal(t, space, actual)
}

func TestVerifyMetadataResource(t *testing.T) {
	source := &pb.DataSource{SpaceId: "crypto", DataSourceId: "binance", Name: "Binance", Status: "active"}
	require.NoError(t, verifyMetadataResource("data_sources", &pb.UpsertDataSourceReq{DataSource: source}, source))
	err := verifyMetadataResource("data_sources", &pb.UpsertDataSourceReq{DataSource: &pb.DataSource{SpaceId: "crypto", DataSourceId: "binance", Name: "X", Status: "active"}}, source)
	require.Error(t, err)
}

func TestSeedToPBHelpers(t *testing.T) {
	space := (seedSpace{SpaceID: "crypto", Name: "Crypto"}).toPB()
	assert.Equal(t, "crypto", space.GetSpaceId())
	assert.Equal(t, "active", space.GetStatus())
	dataset, err := (seedDataset{SpaceID: "crypto", DatasetID: "kline", DataKind: "TIME_SERIES"}).toPB()
	require.NoError(t, err)
	assert.Equal(t, pb.DataKind_DATA_KIND_TIME_SERIES, dataset.GetDataKind())
}

func TestFirstNonEmpty(t *testing.T) {
	assert.Equal(t, "a", firstNonEmpty("", " a ", "b"))
	assert.Equal(t, "", firstNonEmpty("", "  "))
}

type bytesBuffer struct{ b []byte }

func (b *bytesBuffer) Write(p []byte) (int, error) {
	b.b = append(b.b, p...)
	return len(p), nil
}

func TestMetadataSeedYAMLRoundTrip(t *testing.T) {
	seed := metadataSeed{Spaces: []seedSpace{{SpaceID: "crypto", Name: "Crypto"}}}
	raw, err := yaml.Marshal(seed)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "seed.yaml")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	loaded, err := loadMetadataSeed(path)
	require.NoError(t, err)
	assert.Equal(t, seed.Spaces[0].SpaceID, loaded.Spaces[0].SpaceID)
}
