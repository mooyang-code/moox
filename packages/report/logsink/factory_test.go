package logsink

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

// configDecoder 模拟 tRPC 把 plugins.log.default 的配置交给日志装配器。
type configDecoder struct{ outputs log.Config }

func (d configDecoder) Decode(target interface{}) error {
	cfg, ok := target.(*log.Config)
	if !ok {
		return fmt.Errorf("unexpected decode target %T", target)
	}
	*cfg = append(log.Config(nil), d.outputs...)
	return nil
}

// resetGlobal 清掉本进程的输出与登记的钩子，测试前后都清，重复运行时互不影响。
func resetGlobal(t *testing.T) {
	t.Helper()
	previous := log.GetDefaultLogger()
	current.Store(nil)
	setupHooksMu.Lock()
	setupHooks = nil
	setupHooksMu.Unlock()
	t.Cleanup(func() {
		log.SetLogger(previous)
		current.Store(nil)
	})
}

// 调用 InstallDefaultFactory 之后，默认日志按配置文件装配时会自动带上 moox 输出：配置文件里不用写它，
// 所以只换二进制、不改线上配置也能生效。OnSetup 的钩子在默认日志注册好之后才执行，钩子里写的日志（含 process_started）
// 进了本输出；接上发送方之前的日志在队列里等着。经 tRPC 包级函数写出的日志，代码位置仍是调用处。
func TestInstalledFactoryAddsTheSinkAndRunsHooksAfterRegister(t *testing.T) {
	resetGlobal(t)
	t.Setenv("MOOX_BOOT_ID", "boot-9")
	t.Setenv("MOOX_VERSION", "v9.9.9")

	InstallDefaultFactory()
	factory := plugin.Get("log", "default")
	if _, ok := factory.(defaultFactory); !ok {
		t.Fatalf("默认日志的装配器 = %T，应已被接管", factory)
	}
	hooks := 0
	OnSetup(func() {
		hooks++
		ProcessStarted("storage-primary")
		log.Info("钩子里的日志")
	})
	if Attach(identity, (&receiver{}).send) {
		t.Fatal("装配之前 Attach 不应生效")
	}
	// 配置里只有控制台输出，没有 moox。
	if err := factory.Setup("default", configDecoder{outputs: log.Config{{Writer: "console", Level: "fatal"}}}); err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if hooks != 1 {
		t.Fatalf("钩子执行了 %d 次，应为 1 次", hooks)
	}
	_, file, line, _ := runtime.Caller(0)
	log.Errorf("写入失败 %d", 42)
	log.Debug("调试不上报")

	target := &receiver{}
	if !Attach(identity, target.send) {
		t.Fatal("Attach 应当生效")
	}
	current.Load().flush()

	var records []*logshippb.LogRecord
	for _, req := range target.requests() {
		records = append(records, req.GetRecords()...)
	}
	if len(records) != 3 {
		t.Fatalf("上报 = %v，应为 3 条", records)
	}
	byMessage := map[string]*logshippb.LogRecord{}
	for _, record := range records {
		byMessage[record.GetMessage()] = record
	}
	started := byMessage["storage-primary 启动（版本 v9.9.9，启动号 boot-9）"]
	if started == nil || started.GetEvent() != "process_started" || started.GetFields()["version"] != "v9.9.9" || started.GetLevel() != "info" {
		t.Fatalf("process_started = %v", started)
	}
	if byMessage["钩子里的日志"] == nil {
		t.Fatalf("钩子里写的日志没有上报：%v", records)
	}
	failed := byMessage["写入失败 42"]
	if want := fmt.Sprintf("logsink/%s:%d", filepath.Base(file), line+1); failed == nil || failed.GetLevel() != "error" || failed.GetCaller() != want {
		t.Fatalf("错误日志 = %v，代码位置应为 %s", failed, want)
	}
	if req := target.requests()[0]; req.GetBoot() != "boot-9" || req.GetComponent() != identity.Component {
		t.Fatalf("批次身份 = %v", req)
	}

	// 再装配一次（例如测试里）不会重复执行钩子。
	if err := factory.Setup("default", configDecoder{outputs: log.Config{{Writer: "console", Level: "fatal"}}}); err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if hooks != 1 {
		t.Fatalf("钩子执行了 %d 次，应只执行 1 次", hooks)
	}
}

// 配置里已经写了 writer: moox 时不重复添加；配置为空时报错，和 tRPC 自带的装配器一致。
func TestFactoryConfigEdgeCases(t *testing.T) {
	resetGlobal(t)
	if err := (defaultFactory{}).Setup("default", configDecoder{}); err == nil {
		t.Fatal("没有任何输出的配置应报错")
	}
	if err := (defaultFactory{}).Setup("default", nil); err == nil {
		t.Fatal("没有配置时应报错")
	}
	if err := (defaultFactory{}).Setup("default", configDecoder{outputs: log.Config{{Writer: "console", Level: "fatal"}, {Writer: WriterName, Level: "info"}}}); err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if current.Load() == nil {
		t.Fatal("装配之后应已创建输出")
	}
}
