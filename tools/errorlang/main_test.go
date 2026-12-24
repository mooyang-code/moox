package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckReportsEnglishErrorsOnly(t *testing.T) {
	source := `package p
var (
	a = errors.New("task not found")
	b = fmt.Errorf("load task %s: %w", id, err)
	c = errors.New("任务不存在")
	d = fmt.Errorf("%s: %w", id, err)
	e = fmt.Errorf("setup_invalid: %w", err)
	f = store.New("not an error")
	g = retErr(pb.ErrorCode_INVALID_PARAM, "space_id is required")
	h = log.Printf("plain english log")
)`
	found, err := check("p.go", []byte(source))
	require.NoError(t, err)
	require.Equal(t, []string{`p.go:3 "task not found"`, `p.go:4 "load task %s: %w"`, `p.go:9 "space_id is required"`}, found)
}
