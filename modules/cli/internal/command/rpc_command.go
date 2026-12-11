package command

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/spf13/cobra"
)

// 本文件是“管理接口专用命令”的通用实现：每个命令是一条 rpcSpec（服务、方法、参数到请求字段的映射），
// 由 buildRPCCommand 生成 cobra 命令。统一处理 --file、--data、--space-id、--host、--yes、分页、
// ret_info 判定与退出码，各模块的命令只需要写规格表（见 rpc_specs_*.go）。

// gatewayCallDenied 是 gateway call 拒绝的方法：它们的响应含明文密钥或完整 webhook，
// 不能经由通用入口流入 Agent 的对话。专用命令在进程内使用这些值，不会打印。
const secretWriteDenied = "密钥的新建、修改、启停与删除由用户在管理台“系统设置 › 密钥管理”操作；明文不经过 Agent，误删也无法恢复"

var gatewayCallDenied = map[string]string{
	"trpc.moox.ops.SecretMgr/GetSecretValue":                  "返回密钥明文；云账户等凭证由专用命令在进程内使用，需要查看请到管理台“系统设置 › 密钥管理”",
	"trpc.moox.ops.SecretMgr/ExportSecrets":                   "请求含导出口令且响应返回迁移包；备份请用 setup backup（进程内派生口令并加密落盘），不得经由通用入口传递",
	"trpc.moox.ops.SecretMgr/ImportSecrets":                   "请求含口令与迁移包全文；导入由专用命令在进程内处理，不得经由通用入口传递",
	"trpc.moox.monitor.MonitorMgr/ListNotificationChannels":   "返回完整 webhook 地址；告警渠道请到管理台「资源与运维 › 监控告警」的“消息通知设置”查看",
	"trpc.moox.monitor.MonitorMgr/AddNotificationChannel":     "请求与响应含完整 webhook 地址与签名密钥明文；通知渠道的新增请在管理台「资源与运维 › 监控告警」的“消息通知设置”操作",
	"trpc.moox.monitor.MonitorMgr/UpdateNotificationChannel":  "响应含完整 webhook 地址；通知渠道用途的修改请在管理台「资源与运维 › 监控告警」的“消息通知设置”操作",
	"trpc.moox.monitor.MonitorMgr/DeleteNotificationChannel":  "通知渠道的删除请在管理台「资源与运维 › 监控告警」的“消息通知设置”操作",
	"trpc.moox.monitor.MonitorMgr/ExportNotificationChannels": "返回完整 webhook 地址与签名密钥明文；仅供备份命令在进程内加密落盘，不得经由通用入口输出",
	"trpc.moox.monitor.MonitorMgr/ImportNotificationChannels": "请求含完整 webhook 地址与签名密钥明文；仅供 setup install 在进程内恢复备份与写入初始告警渠道，不得经由通用入口传递",
	"trpc.moox.ops.SecretMgr/CreateSecret":                    secretWriteDenied,
	"trpc.moox.ops.SecretMgr/UpdateSecret":                    secretWriteDenied,
	"trpc.moox.ops.SecretMgr/ToggleSecretStatus":              secretWriteDenied,
	"trpc.moox.ops.SecretMgr/DeleteSecret":                    secretWriteDenied,
	"trpc.moox.ops.SecretMgr/EnsureInitialSecret":             "请求含初始密钥明文；仅供 setup init 在进程内写入默认云账号密钥，不得经由通用入口传递",
	"trpc.moox.ops.SysDeploy/SyncTopology":                    "请求含明文 SSH 凭据且会按拓扑整份覆写主机与部署登记；仅供 setup deploy / setup install 内部调用，不得经由通用入口传递",
}

// rpcBusinessError 是服务返回了业务失败（ret_info.code 非成功）。响应已经打印，这里只负责非 0 退出。
type rpcBusinessError struct {
	Code string
	Msg  string
}

func (e *rpcBusinessError) Error() string {
	return fmt.Sprintf("请求失败: %s (code %s)", e.Msg, e.Code)
}

// rpcRetError 读取响应顶层的 ret_info：code 为 0、"0"、"SUCCESS" 或缺省（含未携带 ret_info 字段的响应，如 GetDirectoryRsp 或 protojson 省略零值字段）时视为成功。
func rpcRetError(raw []byte) error {
	var head struct {
		RetInfo *struct {
			Code json.RawMessage `json:"code"`
			Msg  string          `json:"msg"`
		} `json:"ret_info"`
	}
	if json.Unmarshal(raw, &head) != nil || head.RetInfo == nil {
		return nil
	}
	code := strings.Trim(strings.TrimSpace(string(head.RetInfo.Code)), `"`)
	switch code {
	case "", "0", "null", "SUCCESS":
		return nil
	}
	return &rpcBusinessError{Code: code, Msg: head.RetInfo.Msg}
}

// rpcInvocation 描述一次经网关的调用。
type rpcInvocation struct {
	File, Service, Method, SpaceID, HostID string
	Request                                any
}

// invokeRPC 打开操作员网关发起调用，返回原始响应（不判定 ret_info）。
func invokeRPC(ctx context.Context, inv rpcInvocation) (json.RawMessage, error) {
	gateway, err := openCommandGateway(ctx, inv.File, nil)
	if err != nil {
		return nil, err
	}
	defer gateway.Close()
	var response json.RawMessage
	if err := rpcclient.CallGatewayJSON(ctx, gateway, inv.SpaceID, inv.HostID, inv.Service, inv.Method, inv.Request, &response); err != nil {
		return nil, err
	}
	return response, nil
}

// runRPC 发起调用、打印响应，业务失败时先打印再返回错误（退出码非 0）。indent 为 true 时缩进输出。
func runRPC(ctx context.Context, out io.Writer, inv rpcInvocation, indent bool) error {
	response, err := invokeRPC(ctx, inv)
	if err != nil {
		return err
	}
	if err := printRPCResponse(out, response, indent); err != nil {
		return err
	}
	return rpcRetError(response)
}

func printRPCResponse(out io.Writer, response []byte, indent bool) error {
	if indent {
		var buffer bytes.Buffer
		if err := json.Indent(&buffer, response, "", "  "); err == nil {
			response = buffer.Bytes()
		}
	}
	_, err := fmt.Fprintln(out, strings.TrimRight(string(response), "\n"))
	return err
}

// ---- 规格 ----

type rpcFlagKind int

const (
	rpcString    rpcFlagKind = iota
	rpcInt                   // 整数
	rpcFloat                 // 浮点数
	rpcBool                  // 布尔；只在显式传入时写入请求
	rpcStrings               // 可重复或逗号分隔的字符串列表
	rpcTime                  // 数据时间（data_time 及其上下界）：RFC3339 或 UTC 日期简写，按 RFC3339 字符串写入
	rpcInstant               // 时刻（创建、截止、查询起止等墙钟时刻）：输入 RFC3339，换成 int64 毫秒写入
	rpcAfterNow              // 相对当前时间的时长（如 72h），换成 int64 毫秒写入
	rpcJSON                  // JSON 文本，或 @文件
	rpcFile                  // 文件路径（- 为标准输入），内容按字符串写入
	rpcStringMap             // k=v，可重复，按字符串映射写入
	rpcNumberMap             // k=数字，可重复，按数值映射写入
)

type rpcFlag struct {
	Name  string // 参数名（不含 --）；不能用 file、data、yes、space-id、host
	Field string // 请求字段，点号表示嵌套，如 "factor_task.name"
	// AlsoField 非空时同一个值再写进另一个请求字段（例如任务 ID 既在顶层又在 task 对象里）。
	AlsoField string
	Kind      rpcFlagKind
	Usage     string
	Required  bool   // 请求里没有该字段（--data 也没给）时报错
	Default   string // 只用于字符串参数：非空时未显式传入也写入（并作为帮助里的默认值）
}

type rpcPageStyle int

const (
	rpcNoPage   rpcPageStyle = iota
	rpcPageSize              // {"page":{"page":N,"size":M}}，全仓统一的 common.Page 分页
)

type rpcSpec struct {
	Path    []string // 命令路径，如 {"factor", "task", "list"}
	Short   string
	Service string // 完整服务名，如 trpc.moox.factor.FactorMgr
	Method  string
	Flags   []rpcFlag
	Page    rpcPageStyle
	// SpaceField 非空时 --space-id 也写入这个请求字段（通常是 space_id），这时也可以只在 --data 里给出空间。
	SpaceField string
	// NoSpace 是空间无关的方法：不加 --space-id。其余规格一律必须写明空间，没有默认空间。
	NoSpace bool
	// SpaceRequiredBy 非空时只有请求里有这个字段才必须写明空间，没有时可以省略 --space-id、请求不带空间头：
	// 用于服务目录里 space_optional、只有部分请求要空间的方法（strategy validate 给了因子任务才要空间）。
	SpaceRequiredBy string
	// SpaceOptional 是服务目录里 space_optional、空间只走请求头的方法：--space-id 可省略，给了就带空间头按空间裁剪。
	SpaceOptional bool
	Host          bool // 加 --host，指定调用哪台主机上的服务
	HostRequired  bool // --host 必填：服务部署在多台主机上、不指定会静默落到别的主机时用
	Destructive   bool // 默认只预览，--yes 才执行
	// DestructiveIf 非空时按构造后的请求决定本次调用是否需要 --yes 预览（如停用空间/数据集或创建即启用实例）。
	DestructiveIf func(request map[string]any) bool
	AutoIDs       []string // 请求里缺省时自动生成随机 ID 的字段
	// Fixed 是固定写入请求的字段（如启用/停用命令里的 status）。
	Fixed map[string]any
	// Merge 非空时，在发请求（和预览）之前先取回现有对象，把用户给的字段合并进去再提交：
	// 服务端的修改接口是整体替换，只给几个字段会把其余字段清空。
	Merge rpcMerge
	// FormatResponse 非空时，成功响应先经它整理成精简结构再输出（业务失败仍输出原始响应）。
	FormatResponse func(raw []byte) (any, error)
}

// rpcMerge 读取现有对象并把用户给的字段合并进请求。request 是已经构造好的请求，实现里原地改写。
type rpcMerge func(ctx context.Context, inv rpcInvocation, request map[string]any) error

// readOnlyObjectFields 是取回的对象里永远不回传的只读字段。
var readOnlyObjectFields = map[string]bool{"id": true, "created_at": true, "updated_at": true}

// mergeExisting 返回一个合并函数：fetch 取回现有对象，只保留 keep 里的字段（keep 为空表示除只读字段外全部保留），
// 用户在 request[into] 里给出的字段覆盖它，结果写回 request[into]。
func mergeExisting(into string, keep []string, fetch func(ctx context.Context, inv rpcInvocation, request map[string]any) (map[string]any, error)) rpcMerge {
	return func(ctx context.Context, inv rpcInvocation, request map[string]any) error {
		existing, err := fetch(ctx, inv, request)
		if err != nil {
			return fmt.Errorf("取回现有对象失败：%w", err)
		}
		merged := map[string]any{}
		if len(keep) == 0 {
			for key, value := range existing {
				if !readOnlyObjectFields[key] {
					merged[key] = value
				}
			}
		}
		for _, key := range keep {
			if value, ok := existing[key]; ok {
				merged[key] = value
			}
		}
		given, _ := request[into].(map[string]any)
		for key, value := range given {
			merged[key] = value
		}
		request[into] = merged
		return nil
	}
}

// mergeViaGet 用同一个服务的 Get 类方法取回现有对象：getKeys 是“取回请求的字段 ← 本命令请求里的字段路径”，
// from 是响应里对象的路径，into 是合并回提交请求的路径。
func mergeViaGet(method string, getKeys map[string]string, from, into string, keep ...string) rpcMerge {
	return mergeExisting(into, keep, func(ctx context.Context, inv rpcInvocation, request map[string]any) (map[string]any, error) {
		get := map[string]any{}
		for field, source := range getKeys {
			if value, ok := lookupRequest(request, source); ok {
				get[field] = value
			}
		}
		return fetchObject(ctx, inv, method, get, from)
	})
}

// mergeViaGetIfExists 在对象已存在时取回并合并，对象不存在（NOT_FOUND）或显式 --create-only 时直接按新建提交。
func mergeViaGetIfExists(method string, getKeys map[string]string, from, into string, keep ...string) rpcMerge {
	merge := mergeViaGet(method, getKeys, from, into, keep...)
	return func(ctx context.Context, inv rpcInvocation, request map[string]any) error {
		if createOnly, _ := request["create_only"].(bool); createOnly {
			return nil
		}
		err := merge(ctx, inv, request)
		if err != nil && isRPCNotFound(err) {
			return nil
		}
		return err
	}
}

func isRPCNotFound(err error) bool {
	var business *rpcBusinessError
	if !errors.As(err, &business) {
		return false
	}
	switch business.Code {
	case "5", "NOT_FOUND", "6", "DATASET_NOT_FOUND", "7", "SUBJECT_NOT_FOUND", "8", "FIELD_NOT_FOUND", "15", "SPACE_NOT_FOUND":
		return true
	}
	return false
}

func fieldEquals(path, want string) func(map[string]any) bool {
	return func(request map[string]any) bool {
		value, ok := lookupRequestString(request, path)
		return ok && strings.EqualFold(strings.TrimSpace(value), want)
	}
}

func fieldBoolTrue(path string) func(map[string]any) bool {
	return func(request map[string]any) bool {
		value, ok := lookupRequest(request, path)
		flag, _ := value.(bool)
		return ok && flag
	}
}

// fetchObject 调用只读方法，检查 ret_info 后取出响应里 from 路径上的对象。
func fetchObject(ctx context.Context, inv rpcInvocation, method string, getRequest map[string]any, from string) (map[string]any, error) {
	read := inv
	read.Method, read.Request = method, getRequest
	response, err := invokeRPC(ctx, read)
	if err != nil {
		return nil, err
	}
	if err := rpcRetError(response); err != nil {
		return nil, err
	}
	var decoded map[string]any
	if err := json.Unmarshal(response, &decoded); err != nil {
		return nil, err
	}
	object, _ := decoded[from].(map[string]any)
	if object == nil {
		return nil, fmt.Errorf("响应里没有 %s", from)
	}
	return object, nil
}

func (s rpcSpec) key() string { return s.Service + "/" + s.Method }

// ---- 请求构造 ----

func setRequestPath(request map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := request[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			request[part] = next
		}
		request = next
	}
	request[parts[len(parts)-1]] = value
}

func lookupRequest(request map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	current := request
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part].(map[string]any)
		if !ok {
			return nil, false
		}
		current = next
	}
	value, ok := current[parts[len(parts)-1]]
	return value, ok
}

func lookupRequestString(request map[string]any, path string) (string, bool) {
	value, ok := lookupRequest(request, path)
	text, isString := value.(string)
	return text, ok && isString && text != ""
}

func hasRequestPath(request map[string]any, path string) bool {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := request[part].(map[string]any)
		if !ok {
			return false
		}
		request = next
	}
	_, ok := request[parts[len(parts)-1]]
	return ok
}

// readRPCData 读取 --data：JSON 文本、@文件 或 -（标准输入）；为空时返回空对象。
func readRPCData(data string, stdin io.Reader) (map[string]any, error) {
	if strings.TrimSpace(data) == "" {
		return map[string]any{}, nil
	}
	var raw []byte
	switch {
	case data == "-":
		var err error
		if raw, err = io.ReadAll(stdin); err != nil {
			return nil, err
		}
	case strings.HasPrefix(data, "@"):
		var err error
		if raw, err = os.ReadFile(strings.TrimPrefix(data, "@")); err != nil {
			return nil, err
		}
	default:
		raw = []byte(data)
	}
	request := map[string]any{}
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, fmt.Errorf("--data 不是合法的 JSON 对象: %w", err)
	}
	return request, nil
}

func newRPCID() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// flagValue 取出一个参数对应的请求值；未显式传入且没有默认值时 ok 为 false。
func (f rpcFlag) value(cmd *cobra.Command, stdin io.Reader) (value any, ok bool, err error) {
	flags := cmd.Flags()
	if !flags.Changed(f.Name) && f.Default == "" {
		return nil, false, nil
	}
	switch f.Kind {
	case rpcString:
		v, _ := flags.GetString(f.Name)
		if f.Required && strings.TrimSpace(v) == "" {
			return nil, false, nil
		}
		return v, true, nil
	case rpcInt:
		v, _ := flags.GetInt64(f.Name)
		return v, true, nil
	case rpcFloat:
		v, _ := flags.GetFloat64(f.Name)
		return v, true, nil
	case rpcBool:
		v, _ := flags.GetBool(f.Name)
		return v, true, nil
	case rpcStrings:
		v, _ := flags.GetStringSlice(f.Name)
		cleaned := make([]string, 0, len(v))
		for _, item := range v {
			if item = strings.TrimSpace(item); item != "" {
				cleaned = append(cleaned, item)
			}
		}
		if len(cleaned) == 0 {
			return nil, false, nil
		}
		return cleaned, true, nil
	case rpcTime:
		v, _ := flags.GetString(f.Name)
		normalized, err := parseRPCTime(f.Name, v)
		if err != nil {
			return nil, false, err
		}
		return normalized, true, nil
	case rpcInstant:
		v, _ := flags.GetString(f.Name)
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, false, fmt.Errorf("--%s 需要 RFC3339 时刻，例如 2026-10-01T00:00:00Z 或 2026-10-01T08:00:00+08:00", f.Name)
		}
		return at.UnixMilli(), true, nil
	case rpcAfterNow:
		d, _ := flags.GetDuration(f.Name)
		if d <= 0 {
			return nil, false, fmt.Errorf("--%s 需要大于 0 的时长，例如 72h", f.Name)
		}
		return time.Now().Add(d).UnixMilli(), true, nil
	case rpcJSON:
		v, _ := flags.GetString(f.Name)
		raw := []byte(v)
		if strings.HasPrefix(v, "@") {
			if raw, err = os.ReadFile(strings.TrimPrefix(v, "@")); err != nil {
				return nil, false, err
			}
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, false, fmt.Errorf("--%s 不是合法的 JSON: %w", f.Name, err)
		}
		return decoded, true, nil
	case rpcFile:
		v, _ := flags.GetString(f.Name)
		var raw []byte
		if v == "-" {
			raw, err = io.ReadAll(stdin)
		} else {
			raw, err = os.ReadFile(v)
		}
		if err != nil {
			return nil, false, err
		}
		return string(raw), true, nil
	case rpcStringMap:
		v, _ := flags.GetStringToString(f.Name)
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = item
		}
		return out, true, nil
	case rpcNumberMap:
		v, _ := flags.GetStringToString(f.Name)
		out := make(map[string]any, len(v))
		for key, item := range v {
			var number json.Number
			if err := json.Unmarshal([]byte(item), &number); err != nil {
				return nil, false, fmt.Errorf("--%s 的 %s 需要数字，收到 %q", f.Name, key, item)
			}
			out[key] = number
		}
		return out, true, nil
	}
	return nil, false, fmt.Errorf("不支持的参数类型 %d", f.Kind)
}

func (f rpcFlag) register(cmd *cobra.Command) {
	switch f.Kind {
	case rpcInt:
		cmd.Flags().Int64(f.Name, 0, f.Usage)
	case rpcFloat:
		cmd.Flags().Float64(f.Name, 0, f.Usage)
	case rpcBool:
		cmd.Flags().Bool(f.Name, false, f.Usage)
	case rpcStrings:
		cmd.Flags().StringSlice(f.Name, nil, f.Usage)
	case rpcStringMap, rpcNumberMap:
		cmd.Flags().StringToString(f.Name, nil, f.Usage)
	case rpcAfterNow:
		cmd.Flags().Duration(f.Name, 0, f.Usage)
	default:
		cmd.Flags().String(f.Name, f.Default, f.Usage)
	}
}

// buildRequest 把 --data 与各参数合并成请求体：参数优先于 --data。
func (s rpcSpec) buildRequest(cmd *cobra.Command, stdin io.Reader) (map[string]any, error) {
	data, _ := cmd.Flags().GetString("data")
	request, err := readRPCData(data, stdin)
	if err != nil {
		return nil, err
	}
	// 参数默认值（如分页 1/50）不能覆盖 --data 里显式给的值；用户显式传了参数才覆盖。
	for _, flag := range s.Flags {
		value, ok, err := flag.value(cmd, stdin)
		if err != nil {
			return nil, err
		}
		// 没显式传参时，参数的默认值同样不能覆盖 --data 里已给的字段。
		if ok && !cmd.Flags().Changed(flag.Name) && hasRequestPath(request, flag.Field) {
			ok = false
		}
		if ok {
			setRequestPath(request, flag.Field, value)
			if flag.AlsoField != "" {
				setRequestPath(request, flag.AlsoField, value)
			}
		}
	}
	// 空间在参数写进请求之后、核对必填参数之前检查：SpaceRequiredBy 要看参数给没给那个字段。
	if !s.NoSpace {
		if _, err := s.requestSpace(cmd, request); err != nil {
			return nil, err
		}
	}
	for field, value := range s.Fixed {
		setRequestPath(request, field, value)
	}
	if s.Page == rpcPageSize {
		page, _ := cmd.Flags().GetInt64("page")
		size, _ := cmd.Flags().GetInt64("page-size")
		if cmd.Flags().Changed("page") || !hasRequestPath(request, "page.page") {
			setRequestPath(request, "page.page", page)
		}
		if cmd.Flags().Changed("page-size") || !hasRequestPath(request, "page.size") {
			setRequestPath(request, "page.size", size)
		}
	}
	for _, field := range s.AutoIDs {
		if !hasRequestPath(request, field) {
			id, err := newRPCID()
			if err != nil {
				return nil, err
			}
			setRequestPath(request, field, id)
		}
	}
	for _, flag := range s.Flags {
		if flag.Required && !hasRequestPath(request, flag.Field) {
			return nil, fmt.Errorf("缺少 --%s（也可以在 --data 里提供 %s）", flag.Name, flag.Field)
		}
	}
	return request, nil
}

// requestSpace 返回请求所属的空间：--space-id 优先；规格有空间字段时也认 --data 里的值，并把结果写进这个字段。
// 两处都没有就报错：带空间的规格没有默认空间，漏写时不能静默落到某个空间。
// 唯一的例外是 SpaceRequiredBy：请求里没有那个字段时返回空串，请求不带空间头。
func (s rpcSpec) requestSpace(cmd *cobra.Command, request map[string]any) (string, error) {
	space, _ := cmd.Flags().GetString("space-id")
	space = strings.TrimSpace(space)
	if s.SpaceField != "" {
		if space != "" {
			setRequestPath(request, s.SpaceField, space)
		}
		if fromData, ok := lookupRequestString(request, s.SpaceField); ok && strings.TrimSpace(fromData) != "" {
			return strings.TrimSpace(fromData), nil
		}
	} else if space != "" {
		return space, nil
	}
	switch {
	case s.SpaceOptional:
		return "", nil
	case s.SpaceRequiredBy != "" && !hasRequestPath(request, s.SpaceRequiredBy):
		return "", nil
	case s.SpaceRequiredBy != "":
		return "", fmt.Errorf("缺少 --space-id：给了 %s 时要写明空间", s.spaceRequiredByLabel())
	case s.SpaceField != "":
		return "", fmt.Errorf("缺少 --space-id（也可以在 --data 里提供 %s）", s.SpaceField)
	}
	return "", errors.New("缺少 --space-id")
}

// spaceRequiredByLabel 是帮助与报错里 SpaceRequiredBy 的写法：有对应参数时写参数名，否则写请求字段。
func (s rpcSpec) spaceRequiredByLabel() string {
	for _, flag := range s.Flags {
		if flag.Field == s.SpaceRequiredBy {
			return "--" + flag.Name
		}
	}
	return s.SpaceRequiredBy
}

// kind 是帮助文本里的接口性质：破坏性命令默认只预览；其余按内嵌服务目录区分只读与写操作，目录里查不到的按写操作标。
func (s rpcSpec) kind() string {
	if s.Destructive {
		return "破坏性，默认只预览"
	}
	if readOnly, known := gatewayMethodReadOnly(s.Service, s.Method); known && readOnly {
		return "只读"
	}
	return "写操作"
}

// buildRPCCommand 由规格生成命令。
func buildRPCCommand(spec rpcSpec) *cobra.Command {
	cmd := &cobra.Command{
		Use:   spec.Path[len(spec.Path)-1],
		Short: spec.Short,
		Long:  fmt.Sprintf("%s\n\n对应接口：%s %s（%s）。--data 可以提供完整请求 JSON，各参数优先于它。", spec.Short, spec.Service, spec.Method, spec.kind()),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			request, err := spec.buildRequest(cmd, cmd.InOrStdin())
			if err != nil {
				return err
			}
			file, _ := cmd.Flags().GetString("file")
			inv := rpcInvocation{File: file, Service: spec.Service, Method: spec.Method, Request: request}
			if !spec.NoSpace {
				// buildRequest 已核对过空间：没给 --space-id 时，--data 里的空间就是请求所属的空间。
				if inv.SpaceID, err = spec.requestSpace(cmd, request); err != nil {
					return err
				}
			}
			if spec.Host {
				inv.HostID, _ = cmd.Flags().GetString("host")
				if spec.HostRequired && inv.HostID == "" {
					return errors.New("缺少 --host：这个服务部署在多台主机上，要指定查哪一台（moox.toml 里的主机名）")
				}
			}
			// 先基于用户本次给出的字段判断是否破坏性操作，再合并现有对象：
			// 避免只修改已停用对象的名称时，合并回原有 status=disabled 误触发预览。
			destructive := spec.Destructive || (spec.DestructiveIf != nil && spec.DestructiveIf(request))
			if spec.Merge != nil {
				if err := spec.Merge(cmd.Context(), inv, request); err != nil {
					return err
				}
				inv.Request = request
			}
			if destructive {
				if yes, _ := cmd.Flags().GetBool("yes"); !yes {
					return printRPCPreview(cmd, spec, inv, request)
				}
			}
			cmd.SilenceUsage = true
			if spec.FormatResponse != nil {
				response, err := invokeRPC(cmd.Context(), inv)
				if err != nil {
					return err
				}
				if err := rpcRetError(response); err != nil {
					_ = printRPCResponse(cmd.OutOrStdout(), response, true)
					return err
				}
				formatted, err := spec.FormatResponse(response)
				if err != nil {
					return err
				}
				return printJSON(cmd.OutOrStdout(), formatted)
			}
			return runRPC(cmd.Context(), cmd.OutOrStdout(), inv, true)
		},
	}
	cmd.Flags().String("file", defaultSetupFile, "部署配置文件（默认依次读 $MOOX_CONFIG、./moox.toml、~/.config/moox/moox.toml）；用于解析操作员 SSH 网关")
	cmd.Flags().String("data", "", "完整请求 JSON；@文件 读取文件，- 读取标准输入。各参数优先于它")
	switch {
	case spec.SpaceOptional:
		cmd.Flags().String("space-id", "", "空间 ID（可省略；给了就只在这个空间里查看或操作）")
	case spec.SpaceRequiredBy != "":
		cmd.Flags().String("space-id", "", "空间 ID（给了 "+spec.spaceRequiredByLabel()+" 时必填，否则可省略）")
	case !spec.NoSpace:
		cmd.Flags().String("space-id", "", "空间 ID（必填）")
	}
	if spec.Host {
		cmd.Flags().String("host", "", "主机 ID：只调用这台主机上的服务（moox.toml 里的主机名）")
	}
	if spec.Page != rpcNoPage {
		cmd.Flags().Int64("page", 1, "页号，从 1 开始")
		cmd.Flags().Int64("page-size", 50, "每页条数")
	}
	if spec.Destructive || spec.DestructiveIf != nil {
		cmd.Flags().Bool("yes", false, "确认执行；不加只预览将要发出的请求")
	}
	for _, flag := range spec.Flags {
		flag.register(cmd)
	}
	return cmd
}

func printRPCPreview(cmd *cobra.Command, spec rpcSpec, inv rpcInvocation, request map[string]any) error {
	preview := map[string]any{"service": spec.Service, "method": spec.Method, "request": request}
	if inv.SpaceID != "" {
		preview["space_id"] = inv.SpaceID
	}
	if inv.HostID != "" {
		preview["host"] = inv.HostID
	}
	return writePreview(cmd, preview)
}

// writePreview 是所有“默认只预览、--yes 才执行”命令共用的预览输出：标准输出是带 preview:true 的 JSON，
// 提示写标准错误。预览本身成功（退出码 0），Agent 据此把内容给用户确认后再加 --yes。
func writePreview(cmd *cobra.Command, details map[string]any) error {
	out := map[string]any{"preview": true}
	for key, value := range details {
		out[key] = value
	}
	out["next"] = "这是预览，没有执行；确认无误后在命令末尾加 --yes"
	fmt.Fprintln(cmd.ErrOrStderr(), "预览：未执行。确认后加 --yes。")
	return printJSON(cmd.OutOrStdout(), out)
}

// ---- 注册 ----

// rpcGroupShort 是命令组的说明；新建的组必须在这里有说明。
var rpcGroupShort = map[string]string{}

var (
	rpcSpecsMu sync.Mutex
	rpcSpecs   []rpcSpec
)

// registerRPCSpecs 在包初始化时登记规格；命令树在 mountRPCCommands 时才生成，避免依赖各文件 init 的先后。
func registerRPCSpecs(specs ...rpcSpec) {
	rpcSpecsMu.Lock()
	defer rpcSpecsMu.Unlock()
	rpcSpecs = append(rpcSpecs, specs...)
}

func allRPCSpecs() []rpcSpec {
	rpcSpecsMu.Lock()
	defer rpcSpecsMu.Unlock()
	return append([]rpcSpec(nil), rpcSpecs...)
}

var mountRPCOnce sync.Once

// mountRPCCommands 把所有登记过的规格挂到命令树上；已存在的组复用，不存在的新建。
func mountRPCCommands(root *cobra.Command) {
	mountRPCOnce.Do(func() {
		for _, spec := range allRPCSpecs() {
			parent := root
			for i, name := range spec.Path[:len(spec.Path)-1] {
				parent = findOrAddGroup(parent, name, strings.Join(spec.Path[:i+1], " "))
			}
			if existing := findChild(parent, spec.Path[len(spec.Path)-1]); existing != nil {
				panic(fmt.Sprintf("命令 %s 已存在，规格 %s 不能再注册", strings.Join(spec.Path, " "), spec.key()))
			}
			parent.AddCommand(buildRPCCommand(spec))
		}
	})
}

func findChild(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name {
			return child
		}
	}
	return nil
}

func findOrAddGroup(parent *cobra.Command, name, path string) *cobra.Command {
	if child := findChild(parent, name); child != nil {
		return child
	}
	short := rpcGroupShort[path]
	if short == "" {
		panic("命令组 " + path + " 缺少说明（rpcGroupShort）")
	}
	group := &cobra.Command{Use: name, Short: short}
	parent.AddCommand(group)
	return group
}

// ---- 规格里常用的参数写法 ----

func strFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcString, Usage: usage}
}
func reqFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcString, Usage: usage, Required: true}
}
func boolFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcBool, Usage: usage}
}
func intFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcInt, Usage: usage}
}
func listFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcStrings, Usage: usage}
}
func jsonFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcJSON, Usage: usage}
}
func fileFlag(name, field, usage string, required bool) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcFile, Usage: usage, Required: required}
}
func timeFlag(name, field, usage string, required bool) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcTime, Usage: usage, Required: required}
}

// instantFlag 是“时刻”参数：用户写 RFC3339，请求里是 int64 毫秒。
func instantFlag(name, field, usage string, required bool) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcInstant, Usage: usage, Required: required}
}
func afterNowFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcAfterNow, Usage: usage}
}
func mapFlag(name, field, usage string) rpcFlag {
	return rpcFlag{Name: name, Field: field, Kind: rpcStringMap, Usage: usage}
}

// parseRPCTime 接受标准 RFC3339（原样保留），以及不带时区的 UTC 日期时间简写（如 2026-10-12、2026-10-12T08:00）。
func parseRPCTime(name, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("--%s 不能为空", name)
	}
	if _, err := time.Parse(time.RFC3339, value); err == nil {
		return value, nil
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed.UTC().Format(time.RFC3339), nil
		}
	}
	return "", fmt.Errorf("--%s 需要 RFC3339 时间，例如 2026-10-01T00:00:00Z", name)
}

func printJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
