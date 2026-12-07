package command

const (
	secretWriteReason = "密钥的新建、修改、启停与删除由用户在管理台“系统设置 › 密钥管理”操作（明文不经过 Agent；gateway call 与服务目录 ACL 均拒绝这些方法）"
	sshReason         = "管理台的交互式 SSH 终端与文件管理；命令行用 host exec、host get、host put 代替"
	authReason        = "管理台的登录与会话；moox-cli 用自己的网关身份，不需要登录"
)

// handWrittenCoverage 记录不是规格表生成、而是手写实现的命令各自覆盖了管理台的哪些接口（接口 → 命令路径）。
var handWrittenCoverage = map[string]string{
	"trpc.moox.strategy.StrategyMgr/DeleteStrategyInstance": "strategy instance delete",

	"trpc.moox.collector.CollectMgr/InitPackageUpload":     "collector function upload",
	"trpc.moox.collector.CollectMgr/CompletePackageUpload": "collector function upload",
	"trpc.moox.collector.CollectMgr/ListCloudFunctions":    "collector function list",

	"trpc.moox.collector.CollectMgr/CreateTask": "collector task create",
	"trpc.moox.collector.CollectMgr/DeleteTask": "collector task delete",

	"trpc.moox.factor.FactorMgr/PublishUdf":  "udf publish",
	"trpc.moox.factor.FactorMgr/ListUdfs":    "udf list",
	"trpc.moox.factor.FactorMgr/GetUdf":      "udf show",
	"trpc.moox.factor.FactorMgr/ActivateUdf": "udf activate",

	"trpc.moox.monitor.MonitorMgr/ListNotificationChannels": "setup init",
	"trpc.moox.monitor.MonitorMgr/GetAlertMute":             "monitor mute-status",

	"trpc.moox.ops.SecretMgr/ExportSecrets": "setup backup",
	"trpc.moox.ops.SecretMgr/ImportSecrets": "setup backup",

	// 模块生命周期（设计 3.7）：管理台只读；暂停、恢复、放行只给命令行（见 cliOnlyCoverage）。
	"trpc.moox.collector.CollectMgr/GetLifecycle":      "lifecycle status",
	"trpc.moox.strategy.StrategyMgr/GetLifecycle":      "lifecycle status",
	"trpc.moox.trade.TradeConsoleService/GetLifecycle": "lifecycle status",

	"trpc.moox.logcenter.LogCenter/Query":  "logs query",
	"trpc.moox.logcenter.LogCenter/Hits":   "logs hits",
	"trpc.moox.logcenter.LogCenter/Facets": "logs facets",

	"trpc.moox.storage.Metadata/AddTagMembers":    "metadata tag members",
	"trpc.moox.storage.Metadata/RemoveTagMembers": "metadata tag members",
	"trpc.moox.storage.PrimaryStore/UpsertFields": "import",
}

// cliOnlyCoverage 记录管理台不开放、只有 moox-cli 能调用的方法由哪个手写命令覆盖（接口 → 命令路径）。
var cliOnlyCoverage = map[string]string{
	"trpc.moox.ops.SecretMgr/EnsureInitialSecret": "setup init",

	"trpc.moox.monitor.MonitorMgr/ExportNotificationChannels": "setup backup",
	"trpc.moox.monitor.MonitorMgr/ImportNotificationChannels": "setup install",
	"trpc.moox.monitor.MonitorMgr/MuteAlerts":                 "monitor mute",
	"trpc.moox.monitor.MonitorMgr/UnmuteAlerts":               "monitor unmute",

	"trpc.moox.collector.CollectMgr/DeleteCloudFunctions": "collector function delete",
	"trpc.moox.collector.CollectMgr/ProbeFunctionEgress":  "collector function probe-egress",
	"trpc.moox.collector.CollectMgr/SyncSubjects":         "collector subjects sync",
	"trpc.moox.collector.CollectMgr/SetIngestMode":        "collector ingest-mode set",

	"trpc.moox.archive.ArchiveMgr/StartArchiveImport": "import",

	// 模块生命周期的写方法只给命令行：lifecycle 逐个模块，system 编排采集、因子引擎、策略、Trade。
	"trpc.moox.collector.CollectMgr/ControlLifecycle":      "lifecycle pause",
	"trpc.moox.strategy.StrategyMgr/ControlLifecycle":      "lifecycle pause",
	"trpc.moox.trade.TradeConsoleService/ControlLifecycle": "lifecycle pause",
	"trpc.moox.factor.EngineControl/GetLifecycle":          "lifecycle status",
	"trpc.moox.factor.EngineControl/ControlLifecycle":      "lifecycle pause",
	"trpc.moox.factor.EngineControl/CheckTask":             "factor task status",
	"trpc.moox.factor.FactorMgr/ImportFactorCatalog":       "factor import",
	"trpc.moox.factor.EngineControl/WriteSeries":           "import",
	"trpc.moox.factor.EngineControl/GetSeriesFields":       "import",
	"trpc.moox.factor.EngineControl/CheckSeriesSubject":    "import",
	"trpc.moox.factor.EngineControl/GetSeriesBounds":       "import",

	"trpc.moox.storage.PrimaryStore/ReadTimeSeriesRows": "data kline get",
}

// cliGatewayOnly 记录允许 moox-cli 调用、但有意不做专用子命令的底层或进程内方法及原因。
var cliGatewayOnly = map[string]string{
	"trpc.moox.ops.SecretMgr/GetSecretValue":                   "返回明文密钥；仅供 setup/deploy 在进程内读取，gateway call 禁用",
	"trpc.moox.ops.SysDeploy/SyncTopology":                     "按 moox.toml 整份覆写拓扑与主机凭据；仅供 setup deploy / setup install 内部调用，gateway call 禁用",
	"trpc.moox.storage.PrimaryStore/ReadRows":                  "Storage 底层精确键读取，低频排障按需走 gateway call",
	"trpc.moox.storage.PrimaryStore/ReadDatasetChanges":        "Storage 底层变更日志读取，低频排障按需走 gateway call",
	"trpc.moox.storage.PrimaryStore/GetDatasetPeriodCompleted": "Storage 底层周期完成标记查询，低频排障按需走 gateway call",
}

// consoleOnly 记录有意只留在管理台的接口及原因。
var consoleOnly = map[string]string{
	"trpc.moox.infra.Auth/Login":       authReason,
	"trpc.moox.infra.Auth/Logout":      authReason,
	"trpc.moox.infra.Auth/GetUserInfo": authReason,

	"trpc.moox.ops.Ssh/CreateSession":     sshReason,
	"trpc.moox.ops.Ssh/DisconnectSession": sshReason,
	"trpc.moox.ops.Ssh/ResizeWindow":      sshReason,
	"trpc.moox.ops.Ssh/SftpList":          sshReason,
	"trpc.moox.ops.Ssh/SftpMkdir":         sshReason,
	"trpc.moox.ops.Ssh/SftpDelete":        sshReason,

	"trpc.moox.monitor.MonitorMgr/AddNotificationChannel":    "告警渠道的增删改在管理台「资源与运维 › 监控告警」的“消息通知设置”做（不经命令行传 Webhook 与签名密钥明文）",
	"trpc.moox.monitor.MonitorMgr/UpdateNotificationChannel": "通知渠道用途修改在管理台「资源与运维 › 监控告警」的“消息通知设置”做",
	"trpc.moox.monitor.MonitorMgr/DeleteNotificationChannel": "告警渠道的增删改在管理台「资源与运维 › 监控告警」的“消息通知设置”做",

	"trpc.moox.ops.SecretMgr/CreateSecret":       secretWriteReason,
	"trpc.moox.ops.SecretMgr/UpdateSecret":       secretWriteReason,
	"trpc.moox.ops.SecretMgr/DeleteSecret":       secretWriteReason,
	"trpc.moox.ops.SecretMgr/ToggleSecretStatus": secretWriteReason,
}
