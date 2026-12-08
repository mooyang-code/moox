package command

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

func TestConfigInitCommandReportsOnlyStatusAndUsesDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(topology.ConfigEnv, "")

	original := runConfigInit
	t.Cleanup(func() { runConfigInit = original })
	var got configinit.Options
	runConfigInit = func(_ context.Context, options configinit.Options) (configinit.Result, error) {
		got = options
		return configinit.Result{Path: "/work/moox.toml", SecretsPath: "/work/moox.secrets.toml", Hosts: []string{"control", "storage"}}, nil
	}
	cmd := newConfigInitCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	wantOutput := filepath.Join(home, ".config", "moox", topology.FileName)
	if got.Output != wantOutput || !got.EnsureDir || got.Timeout != configinit.DefaultTimeout || got.Notice == nil {
		t.Fatalf("默认选项 = %+v，期望 Output=%q EnsureDir=true", got, wantOutput)
	}
	for _, want := range []string{`"status":"written"`, `"path":"/work/moox.toml"`, `"secrets_path":"/work/moox.secrets.toml"`, `"hosts":["control","storage"]`, "moox-cli setup validate"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("输出缺少 %q: %s", want, stdout.String())
		}
	}
}

func TestConfigInitCommandPassesFlagsAndErrors(t *testing.T) {
	original := runConfigInit
	t.Cleanup(func() { runConfigInit = original })
	var got configinit.Options
	runConfigInit = func(_ context.Context, options configinit.Options) (configinit.Result, error) {
		got = options
		return configinit.Result{}, errors.New("录入页已超过 2m0s 没有提交")
	}
	cmd := newConfigInitCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--output", "./moox.toml.new", "--timeout", "2m"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "没有提交") {
		t.Fatalf("err = %v", err)
	}
	wantAbs, absErr := filepath.Abs("./moox.toml.new")
	if absErr != nil {
		t.Fatal(absErr)
	}
	if got.Output != wantAbs || got.EnsureDir || got.Timeout != 2*time.Minute {
		t.Fatalf("选项 = %+v，期望 Output=%q EnsureDir=false", got, wantAbs)
	}
	cmd = newConfigInitCommand()
	cmd.SetArgs([]string{"unexpected"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil {
		t.Fatal("不接受位置参数")
	}
}

func TestConfigCommandRegistersInitPathEncryptGetSetAndUnset(t *testing.T) {
	cmd := newConfigCommand()
	names := map[string]bool{}
	for _, sub := range cmd.Commands() {
		names[sub.Name()] = true
	}
	for _, want := range []string{"init", "path", "encrypt", "get", "set", "unset"} {
		if !names[want] {
			t.Fatalf("config 命令下应有 %s", want)
		}
	}
	for _, removed := range []string{"edit", "migrate", "notification", "backup", "restore"} {
		if names[removed] {
			t.Fatalf("config %s 已删除", removed)
		}
	}
}
