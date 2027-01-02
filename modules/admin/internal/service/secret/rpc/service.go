// Package rpc 提供 secret 对外的 trpc 普通 RPC 服务实现，
// 承载密钥管理 API（CRUD + 启用/禁用），
// 由主机网关转发原生 tRPC；控制台通过生成的 handler 在 Admin 进程内调用。
package rpc

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"

	"github.com/mooyang-code/moox/modules/admin/internal/service/auth"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/dao"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/model"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"gorm.io/gorm"

	"trpc.group/trpc-go/trpc-go/log"
)

// 合法的密钥分类：只有用户录入的密钥。主机 SSH 凭据在 t_hosts，EventBus 角色令牌在 t_eventbus_tokens，都不经过本服务。
var validCategories = map[string]bool{
	"exchange": true,
	"cloud":    true,
	"other":    true,
}

// 合法的密钥类型
var validSecretTypes = map[string]bool{
	"api_key":     true,
	"password":    true,
	"token":       true,
	"certificate": true,
	"ssh_key":     true,
	"other":       true,
}

// normalizeSecret 校验并补齐一条要写入的用户密钥，创建、初始写入、更新与导入共用：名称与分类必填，分类、类型、状态取值合法，
// extra_config 为空时记为 "{}"，否则必须是 JSON 对象。密钥值各入口规则不同（更新时为空表示不改），由调用方自己校验。
// 返回的错误信息可以直接给用户看。
func normalizeSecret(record *model.Secret) error {
	record.Name = strings.TrimSpace(record.Name)
	switch {
	case record.Name == "":
		return errors.New("密钥名称不能为空")
	case !validCategories[record.Category]:
		return errors.New("密钥分类无效")
	case record.SecretType != "" && !validSecretTypes[record.SecretType]:
		return errors.New("密钥类型无效")
	case record.Status != "" && record.Status != "active" && record.Status != "inactive":
		return errors.New("状态值无效，仅支持 active/inactive")
	}
	if record.SecretType == "" {
		record.SecretType = "api_key"
	}
	if record.Status == "" {
		record.Status = "active"
	}
	if strings.TrimSpace(record.ExtraConfig) == "" {
		record.ExtraConfig = "{}"
	} else if _, err := decodeExtraConfig(record.ExtraConfig); err != nil {
		return err
	}
	if isHyperliquidSecret(record) {
		if _, err := validateAndNormalizeHyperliquidSecret(record); err != nil {
			return err
		}
	}
	return nil
}

// secretStore 由 *dao.SecretDAO 直接实现。
type secretStore interface {
	Create(ctx context.Context, secret *model.Secret) error
	Update(ctx context.Context, secret *model.Secret) error
	Delete(ctx context.Context, secretID string) error
	FindByID(ctx context.Context, secretID string) (*model.Secret, error)
	List(ctx context.Context, offset, limit int, filters *dao.SecretFilters) ([]model.Secret, int64, error)
	UpdateStatus(ctx context.Context, secretID, status string) error
}

// Service 实现 pb.SecretMgrService，承载密钥管理 API 的业务逻辑。
type Service struct {
	pb.UnimplementedSecretMgr
	store         secretStore
	hyperliquidMu sync.Mutex
}

// NewService 创建 SecretMgr RPC 实现。
func NewService(store secretStore) *Service {
	return &Service{store: store}
}

// ========== 密钥 CRUD ==========

// ListSecrets 分页默认值与上限。
const (
	defaultListSecretsPageSize = 50
	maxListSecretsPageSize     = 200
)

// ListSecrets 分页列出密钥（统一使用 common.Page / common.PageResult）。
func (s *Service) ListSecrets(ctx context.Context, req *pb.ListSecretsReq) (*pb.ListSecretsRsp, error) {
	filters := &dao.SecretFilters{
		Keyword:  req.GetKeyword(),
		Category: req.GetCategory(),
		Provider: req.GetProvider(),
		Status:   req.GetStatus(),
	}
	page, size := int(req.GetPage().GetPage()), int(req.GetPage().GetSize())
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = defaultListSecretsPageSize
	}
	if size > maxListSecretsPageSize {
		size = maxListSecretsPageSize
	}
	offset := (page - 1) * size
	secrets, total, err := s.store.List(ctx, offset, size, filters)
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] ListSecrets failed: %v", err)
		return &pb.ListSecretsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥列表失败")}, nil
	}
	pbSecrets := make([]*pb.Secret, 0, len(secrets))
	for i := range secrets {
		pbSecrets = append(pbSecrets, secretModelToPB(&secrets[i]))
	}
	return &pb.ListSecretsRsp{
		RetInfo: retOK(),
		Secrets: pbSecrets,
		PageResult: &commonpb.PageResult{
			Page:       uint32(page),
			Size:       uint32(size),
			Total:      uint32(total),
			HasMore:    int64(page)*int64(size) < total,
			TotalState: commonpb.TotalState_EXACT,
		},
	}, nil
}

// GetSecret 获取密钥详情（脱敏）。
func (s *Service) GetSecret(ctx context.Context, req *pb.GetSecretReq) (*pb.GetSecretRsp, error) {
	if req.GetSecretId() == "" {
		return &pb.GetSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	secretRecord, err := s.store.FindByID(ctx, req.GetSecretId())
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] GetSecret failed: %v", err)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &pb.GetSecretRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		return &pb.GetSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
	}
	return &pb.GetSecretRsp{RetInfo: retOK(), Secret: secretModelToPB(secretRecord)}, nil
}

// GetSecretValue 仅留给 moox-cli 按密钥 ID 读取明文（如 setup 命令）；业务组件各自使用专用方法。
func (s *Service) GetSecretValue(ctx context.Context, req *pb.GetSecretValueReq) (*pb.GetSecretValueRsp, error) {
	if req.GetSecretId() == "" {
		return &pb.GetSecretValueRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	secretRecord, err := s.store.FindByID(ctx, req.GetSecretId())
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] GetSecretValue failed: %v", err)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &pb.GetSecretValueRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		return &pb.GetSecretValueRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
	}
	if secretRecord.Status != "" && secretRecord.Status != "active" {
		return &pb.GetSecretValueRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥未启用")}, nil
	}
	return &pb.GetSecretValueRsp{RetInfo: retOK(), Secret: secretModelToPlainPB(secretRecord)}, nil
}

// GetExchangeCredential 按密钥 ID 返回交易所密钥明文，只放行类别 exchange、状态 active 的密钥。
// 它是给 Trade 的专用方法：靠服务目录“按方法授权”只放行 Trade，再由这里在服务端校验类别与状态，
// Trade 拿不到云账号等其他类别的密钥。
func (s *Service) GetExchangeCredential(ctx context.Context, req *pb.GetExchangeCredentialReq) (*pb.GetExchangeCredentialRsp, error) {
	if strings.TrimSpace(req.GetSecretId()) == "" {
		return &pb.GetExchangeCredentialRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	record, err := s.store.FindByID(ctx, req.GetSecretId())
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &pb.GetExchangeCredentialRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		log.ErrorContextf(ctx, "[Secret] GetExchangeCredential failed: %v", err)
		return &pb.GetExchangeCredentialRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
	}
	// 状态必须明确是 active：空状态不当作启用。
	if record.Category != "exchange" || record.Status != "active" {
		return &pb.GetExchangeCredentialRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "只能读取类别为 exchange 且已启用的密钥")}, nil
	}
	return &pb.GetExchangeCredentialRsp{RetInfo: retOK(), Secret: secretModelToPlainPB(record)}, nil
}

// GetReadonlyExchangeKey 按属性查找启用的交易所正式环境只读 Key，只返回其公开标识 key_id，
// 不返回密钥值与额外配置。
// 它是给 Collector 的专用方法：靠服务目录“按方法授权”，Collector 只被放行这一个方法，拿不到 Trade 的交易密钥。
// extra_config 是密文，不能用 SQL 过滤：先按类别与厂商列出并解密，再在内存判断。
func (s *Service) GetReadonlyExchangeKey(ctx context.Context, req *pb.GetReadonlyExchangeKeyReq) (*pb.GetReadonlyExchangeKeyRsp, error) {
	exchange := req.GetExchange()
	if exchange != "binance" && exchange != "okx" && exchange != providerHyperliquid {
		return &pb.GetReadonlyExchangeKeyRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "exchange 只能是 binance、okx 或 hyperliquid")}, nil
	}
	for offset := 0; ; offset += exportPageSize {
		records, total, err := s.store.List(ctx, offset, exportPageSize, &dao.SecretFilters{
			Category: "exchange",
			Provider: exchange,
		})
		if err != nil {
			log.ErrorContextf(ctx, "[Secret] GetReadonlyExchangeKey failed: %v", err)
			return &pb.GetReadonlyExchangeKeyRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询只读 Key 失败")}, nil
		}
		for i := range records {
			if isMatchingReadonlyExchangeKey(&records[i], exchange) {
				return &pb.GetReadonlyExchangeKeyRsp{RetInfo: retOK(), KeyId: records[i].KeyID}, nil
			}
		}
		if len(records) < exportPageSize || int64(offset+exportPageSize) >= total {
			break
		}
	}
	return &pb.GetReadonlyExchangeKeyRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "没有配置只读 Key")}, nil
}

// isMatchingReadonlyExchangeKey 判断一条解密后的密钥是否符合下架检测只读 Key 条件：
// 类别为 exchange、提供方相符、启用、key_id 非空、extra_config 标记 readonly 为真、环境为 production 或缺省。
func isMatchingReadonlyExchangeKey(record *model.Secret, exchange string) bool {
	if record == nil || record.Category != "exchange" || !strings.EqualFold(strings.TrimSpace(record.Provider), exchange) {
		return false
	}
	if record.Status != "" && record.Status != "active" {
		return false
	}
	if strings.TrimSpace(record.KeyID) == "" {
		return false
	}
	object, err := decodeExtraConfig(record.ExtraConfig)
	if err != nil || !extraConfigBool(object["readonly"]) {
		return false
	}
	// 查找时缺环境这一项视为正式环境，确保从旧备份导回的只读密钥仍能被找到。
	rawEnv, exists := object["environment"]
	if !exists || rawEnv == nil {
		return true
	}
	env, ok := rawEnv.(string)
	if !ok {
		return false
	}
	env = strings.ToLower(strings.TrimSpace(env))
	return env == "" || env == "production"
}

func extraConfigBool(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	default:
		return false
	}
}

// EnsureInitialSecret 按固定 secret_id 只建不改地写入初始密钥（仅供 moox-cli setup init 使用）。
// 不存在时按传入的固定 secret_id 创建；已存在时以管理台为准、不覆盖不报错（一致返回 unchanged，不一致返回 kept）。
func (s *Service) EnsureInitialSecret(ctx context.Context, req *pb.EnsureInitialSecretReq) (*pb.EnsureInitialSecretRsp, error) {
	secretRecord := secretPBToModel(req.GetSecret())
	if secretRecord == nil {
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥配置不能为空")}, nil
	}
	secretRecord.SecretID = strings.TrimSpace(secretRecord.SecretID)
	secretRecord.KeyID = strings.TrimSpace(secretRecord.KeyID)
	if secretRecord.SecretID == "" {
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	if secretRecord.SecretValue == "" {
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值不能为空")}, nil
	}
	if isMaskedSecret(secretRecord.SecretValue) {
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请输入明文")}, nil
	}
	if err := normalizeSecret(secretRecord); err != nil {
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
	}
	if strings.TrimSpace(secretRecord.Creator) == "" {
		secretRecord.Creator = "setup"
	}

	if isHyperliquidSecret(secretRecord) {
		s.hyperliquidMu.Lock()
		defer s.hyperliquidMu.Unlock()
	}

	if existing, err := s.store.FindByID(ctx, secretRecord.SecretID); err == nil {
		return &pb.EnsureInitialSecretRsp{
			RetInfo:  retOK(),
			Action:   initialSecretExistingAction(existing, secretRecord),
			SecretId: existing.SecretID,
		}, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		log.ErrorContextf(ctx, "[Secret] EnsureInitialSecret lookup failed: %v", err)
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询初始密钥失败")}, nil
	}

	if isHyperliquidSecret(secretRecord) && secretRecord.Status == "active" {
		identity, ok := extractHyperliquidIdentity(secretRecord.ExtraConfig)
		if !ok {
			return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "Hyperliquid 密钥配置无效")}, nil
		}
		if err := s.checkHyperliquidUniqueness(ctx, identity, secretRecord.SecretValue, ""); err != nil {
			return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
		}
	}

	if err := s.store.Create(ctx, secretRecord); err != nil {
		// 并发写入撞唯一约束时再读一次，已存在则按只建不改语义返回。
		if existing, findErr := s.store.FindByID(ctx, secretRecord.SecretID); findErr == nil {
			return &pb.EnsureInitialSecretRsp{
				RetInfo:  retOK(),
				Action:   initialSecretExistingAction(existing, secretRecord),
				SecretId: existing.SecretID,
			}, nil
		}
		log.ErrorContextf(ctx, "[Secret] EnsureInitialSecret create failed: %v", err)
		if errors.Is(err, dao.ErrMaskedValue) {
			return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请输入明文")}, nil
		}
		return &pb.EnsureInitialSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "写入初始密钥失败")}, nil
	}
	return &pb.EnsureInitialSecretRsp{RetInfo: retOK(), Action: "created", SecretId: secretRecord.SecretID}, nil
}

func initialSecretExistingAction(existing, desired *model.Secret) string {
	metadataMatches := existing.Name == desired.Name &&
		existing.Category == desired.Category &&
		existing.Provider == desired.Provider &&
		existing.SecretType == desired.SecretType &&
		existing.KeyID == desired.KeyID &&
		existing.Status == desired.Status
	if metadataMatches && subtle.ConstantTimeCompare([]byte(existing.SecretValue), []byte(desired.SecretValue)) == 1 {
		return "unchanged"
	}
	return "kept"
}

// GetCloudCredential 按密钥 ID 返回调腾讯云用的云账号密钥明文，只放行类别 cloud、厂商 tencent、状态 active 的密钥。
// 它是给 Collector 的专用方法：网关转发会丢掉调用方元数据，不能在 GetSecretValue 里按调用方限定，
// 所以靠服务目录“按方法授权”只放行 Collector，再由这里在服务端校验类别，Collector 拿不到交易所等其他密钥。
func (s *Service) GetCloudCredential(ctx context.Context, req *pb.GetCloudCredentialReq) (*pb.GetCloudCredentialRsp, error) {
	if strings.TrimSpace(req.GetSecretId()) == "" {
		return &pb.GetCloudCredentialRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	record, err := s.store.FindByID(ctx, req.GetSecretId())
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &pb.GetCloudCredentialRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		log.ErrorContextf(ctx, "[Secret] GetCloudCredential failed: %v", err)
		return &pb.GetCloudCredentialRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
	}
	// 状态必须明确是 active：空状态不当作启用。
	if record.Category != "cloud" || record.Provider != "tencent" || record.Status != "active" {
		return &pb.GetCloudCredentialRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "只能读取类别为 cloud、厂商为 tencent 且已启用的密钥")}, nil
	}
	if strings.TrimSpace(record.KeyID) == "" || record.SecretValue == "" {
		return &pb.GetCloudCredentialRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "云账号密钥不完整：缺少 key_id 或密钥值")}, nil
	}
	return &pb.GetCloudCredentialRsp{RetInfo: retOK(), Credential: &pb.CloudCredential{SecretId: record.SecretID, KeyId: record.KeyID, SecretValue: record.SecretValue}}, nil
}

// CreateSecret 创建密钥。
func (s *Service) CreateSecret(ctx context.Context, req *pb.CreateSecretReq) (*pb.CreateSecretRsp, error) {
	secretRecord := secretPBToModel(req.GetSecret())
	if secretRecord == nil {
		return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥配置不能为空")}, nil
	}
	if secretRecord.SecretValue == "" {
		return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值不能为空")}, nil
	}
	if isMaskedSecret(secretRecord.SecretValue) {
		return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请输入明文")}, nil
	}
	if err := normalizeSecret(secretRecord); err != nil {
		return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
	}
	// 从会话自动填充 creator，忽略客户端传入值
	if userID, username, err := auth.GetUserInfoFromCtx(ctx); err == nil && username != "" {
		secretRecord.Creator = username
	} else if userID != "" {
		secretRecord.Creator = userID
	}
	if isHyperliquidSecret(secretRecord) {
		s.hyperliquidMu.Lock()
		defer s.hyperliquidMu.Unlock()
		if secretRecord.Status == "active" {
			identity, ok := extractHyperliquidIdentity(secretRecord.ExtraConfig)
			if !ok {
				return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "Hyperliquid 密钥配置无效")}, nil
			}
			if err := s.checkHyperliquidUniqueness(ctx, identity, secretRecord.SecretValue, ""); err != nil {
				return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
			}
		}
	}
	secretRecord.SecretID = dao.GenerateSecretID()
	if err := s.store.Create(ctx, secretRecord); err != nil {
		log.ErrorContextf(ctx, "[Secret] CreateSecret failed: %v", err)
		if errors.Is(err, dao.ErrMaskedValue) {
			return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请输入明文")}, nil
		}
		return &pb.CreateSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "创建密钥失败")}, nil
	}
	return &pb.CreateSecretRsp{RetInfo: retOK(), SecretId: secretRecord.SecretID}, nil
}

// UpdateSecret 只改名称、描述、分类、厂商、类型这些元数据；密钥材料（key_id、secret_value，以及
// extra_config 里 passphrase 等敏感字段）创建后不可修改，提交了不一样的内容会被拒绝——要换密钥材料只能
// 新建一条、把引用方（比如交易账户）改指到新的 secret_id，再删掉旧的，不能原地改。extra_config 里非敏感的
// 字段（比如交易所密钥的 environment、readonly）不算密钥材料，仍然可以改——这是已有功能（提示旧密钥补标
// 环境）要用到的，不能一起锁死。
//
// 为什么锁密钥材料：原地改密钥材料会绕过引用方（trade 模块的 CredentialSecretID、ExchangeUID 判重）在
// 创建/更新那一刻做的一次性检查——改完内容后，密钥 ID 没变，但背后可能已经是另一个真实账户，没有任何机制
// 会重新判重。只允许创建、删除，不允许原地改，这类检查就不会被绕过。description 仍然可以清空；extra_config
// 为空记为 "{}"，否则必须是 JSON 对象。状态由 ToggleSecretStatus 修改。
func (s *Service) UpdateSecret(ctx context.Context, req *pb.UpdateSecretReq) (*pb.UpdateSecretRsp, error) {
	if req.GetSecretId() == "" {
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}

	// 从读取 existing 起至写库完成全程持有 s.hyperliquidMu，确保与 ToggleSecretStatus / CreateSecret / ImportSecrets 严格互斥，
	// 消除 inactive 密钥修改环境后并发启用造成的 TOCTOU 窗口与陈旧状态回写。
	s.hyperliquidMu.Lock()
	defer s.hyperliquidMu.Unlock()

	// 先查出现有记录
	existing, err := s.store.FindByID(ctx, req.GetSecretId())
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] UpdateSecret GetSecret failed: %v", err)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
	}

	next := *existing
	next.Name, next.Description, next.KeyID = req.GetName(), req.GetDescription(), req.GetKeyId()
	next.Category, next.Provider, next.SecretType = req.GetCategory(), req.GetProvider(), req.GetSecretType()
	next.ExtraConfig = req.GetExtraConfig()

	// secret_value 为空表示不修改密钥值；非空时先拒绝脱敏值，再交由 normalizeSecret 做格式校验（如 Hyperliquid 32 字节 hex 私钥）。
	if secretValue := req.GetSecretValue(); secretValue != "" {
		if isMaskedSecret(secretValue) {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请重新输入明文")}, nil
		}
		next.SecretValue = secretValue
	}

	if err := normalizeSecret(&next); err != nil {
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
	}
	// 响应里敏感项（如 OKX passphrase）是脱敏占位，原样提交回来表示保持原值。
	if next.ExtraConfig, err = mergeExtraConfig(existing.ExtraConfig, next.ExtraConfig); err != nil {
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
	}

	// 密钥材料创建后不可修改：key_id、secret_value 原样提交回来（或脱敏占位符被还原成原值），
	// extra_config 里的敏感字段（passphrase 等）也必须原样，才允许通过；非敏感字段（environment、
	// readonly 等）不受限制。真的改了密钥材料的任何一项都拒绝。
	if next.KeyID != existing.KeyID || next.SecretValue != existing.SecretValue ||
		sensitiveExtraFieldsChanged(existing.ExtraConfig, next.ExtraConfig) {
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM,
			"密钥材料（Key ID、密钥值、passphrase 等敏感字段）创建后不可修改，如需更换请新建一条密钥并把引用方改过去，再删除旧的")}, nil
	}
	if isHyperliquidSecret(existing) && (!isHyperliquidSecret(&next) || hyperliquidWalletFieldsChanged(existing.ExtraConfig, next.ExtraConfig)) {
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM,
			"Hyperliquid 密钥的交易所归属、主钱包地址和 Vault 地址创建后不可修改，如需更换请新建一条密钥并把引用方改过去，再删除旧的")}, nil
	}
	if isHyperliquidSecret(&next) && (next.Status == "" || next.Status == "active") {
		identity, ok := extractHyperliquidIdentity(next.ExtraConfig)
		if !ok {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "Hyperliquid 密钥配置无效")}, nil
		}
		if err := s.checkHyperliquidUniqueness(ctx, identity, next.SecretValue, existing.SecretID); err != nil {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
		}
	}

	if err := s.store.Update(ctx, &next); err != nil {
		log.ErrorContextf(ctx, "[Secret] UpdateSecret failed: %v", err)
		if errors.Is(err, dao.ErrSecretNotFound) {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在")}, nil
		}
		if errors.Is(err, dao.ErrMaskedValue) {
			return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "密钥值疑似脱敏后的值，请输入明文")}, nil
		}
		return &pb.UpdateSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "更新密钥失败")}, nil
	}
	return &pb.UpdateSecretRsp{RetInfo: retOK()}, nil
}

// DeleteSecret 物理硬删除密钥。
func (s *Service) DeleteSecret(ctx context.Context, req *pb.DeleteSecretReq) (*pb.DeleteSecretRsp, error) {
	if req.GetSecretId() == "" {
		return &pb.DeleteSecretRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	if err := s.store.Delete(ctx, req.GetSecretId()); err != nil {
		log.ErrorContextf(ctx, "[Secret] DeleteSecret failed: %v", err)
		if errors.Is(err, dao.ErrSecretNotFound) {
			return &pb.DeleteSecretRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在或已被删除")}, nil
		}
		return &pb.DeleteSecretRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "删除密钥失败")}, nil
	}
	return &pb.DeleteSecretRsp{RetInfo: retOK()}, nil
}

// ToggleSecretStatus 启用/禁用密钥。
func (s *Service) ToggleSecretStatus(ctx context.Context, req *pb.ToggleSecretStatusReq) (*pb.ToggleSecretStatusRsp, error) {
	if req.GetSecretId() == "" {
		return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "secret_id不能为空")}, nil
	}
	status := req.GetStatus()
	if status != "active" && status != "inactive" {
		return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "状态值无效，仅支持 active/inactive")}, nil
	}
	s.hyperliquidMu.Lock()
	defer s.hyperliquidMu.Unlock()
	if status == "active" {
		existing, err := s.store.FindByID(ctx, req.GetSecretId())
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在或已被删除")}, nil
			}
			log.ErrorContextf(ctx, "[Secret] ToggleSecretStatus lookup failed: %v", err)
			return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "查询密钥失败")}, nil
		}
		if isHyperliquidSecret(existing) {
			identity, ok := extractHyperliquidIdentity(existing.ExtraConfig)
			if !ok {
				return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "Hyperliquid 密钥配置无效，请检查主钱包地址和环境")}, nil
			}
			if err := s.checkHyperliquidUniqueness(ctx, identity, existing.SecretValue, existing.SecretID); err != nil {
				return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
			}
		}
	}
	if err := s.store.UpdateStatus(ctx, req.GetSecretId(), status); err != nil {
		log.ErrorContextf(ctx, "[Secret] ToggleSecretStatus failed: %v", err)
		if errors.Is(err, dao.ErrSecretNotFound) {
			return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_NOT_FOUND, "密钥不存在或已被删除")}, nil
		}
		return &pb.ToggleSecretStatusRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "更新密钥状态失败")}, nil
	}
	return &pb.ToggleSecretStatusRsp{RetInfo: retOK()}, nil
}

// ========== 辅助函数 ==========

func retOK() *pb.RetInfo {
	return &pb.RetInfo{Code: pb.ErrorCode_SUCCESS, Msg: "success"}
}

func retErr(code pb.ErrorCode, msg string) *pb.RetInfo {
	return &pb.RetInfo{Code: code, Msg: msg}
}

// maskChar 脱敏替换字符，使用 • (U+2022 BULLET) 而非 *，
// 避免真实密钥中可能出现的 * 被误判为脱敏串。
const maskChar = "•"

// isMaskedSecret 判断值是否为脱敏串（含 • 字符）。
// 真实密钥（API Key、密码、Token、证书、SSH Key）不会包含 •。
func isMaskedSecret(value string) bool {
	return strings.Contains(value, maskChar)
}

// secretModelToPB model.Secret → pb.Secret，secret_value 脱敏处理。
func secretModelToPB(s *model.Secret) *pb.Secret {
	if s == nil {
		return nil
	}
	return &pb.Secret{
		Id:          int32(s.ID),
		SecretId:    s.SecretID,
		Name:        s.Name,
		Description: s.Description,
		Category:    s.Category,
		Provider:    s.Provider,
		SecretType:  s.SecretType,
		KeyId:       s.KeyID,
		SecretValue: maskSecretValue(s.SecretValue),
		ExtraConfig: redactExtraConfig(s.ExtraConfig),
		Status:      s.Status,
		Creator:     s.Creator,
		CreatedAt:   s.CreateTime,
		UpdatedAt:   s.ModifyTime,
	}
}

func secretModelToPlainPB(s *model.Secret) *pb.SecretMaterial {
	if s == nil {
		return nil
	}
	return &pb.SecretMaterial{
		SecretId: s.SecretID, Name: s.Name, Description: s.Description,
		Category: s.Category, Provider: s.Provider, SecretType: s.SecretType,
		KeyId: s.KeyID, SecretValue: s.SecretValue, ExtraConfig: s.ExtraConfig, Status: s.Status,
	}
}

// secretPBToModel pb.Secret → model.Secret（创建时用，不含 ID/时间戳）。
func secretPBToModel(s *pb.Secret) *model.Secret {
	if s == nil {
		return nil
	}
	return &model.Secret{
		SecretID:    s.GetSecretId(),
		Name:        s.GetName(),
		Description: s.GetDescription(),
		Category:    s.GetCategory(),
		Provider:    s.GetProvider(),
		SecretType:  s.GetSecretType(),
		KeyID:       s.GetKeyId(),
		SecretValue: s.GetSecretValue(),
		ExtraConfig: s.GetExtraConfig(),
		Status:      s.GetStatus(),
		Creator:     s.GetCreator(),
	}
}

// maskSecretValue 对密钥值进行脱敏处理。
// 按 Unicode 码点（[]rune）计数与切片，避免多字节 UTF-8 字符被按字节截断破坏编码。
// 使用 • (U+2022 BULLET) 作为遮盖字符，避免与真实密钥中的 * 混淆。
// 规则：
//
//	≤4 字符:  全部遮盖
//	5~8 字符: 保留前2+后2，中间遮盖
//	>8 字符:  保留前4+后4，中间遮盖
func maskSecretValue(value string) string {
	if value == "" {
		return ""
	}
	runes := []rune(value)
	n := len(runes)
	if n <= 4 {
		return strings.Repeat(maskChar, n)
	}
	prefix, suffix := 2, 2
	if n > 8 {
		prefix, suffix = 4, 4
	}
	return string(runes[:prefix]) + strings.Repeat(maskChar, n-prefix-suffix) + string(runes[n-suffix:])
}

const maskedExtraValue = "******"

var sensitiveExtraKeys = []string{"passphrase", "password", "secret", "token", "private"}

func sensitiveExtraKey(key string) bool {
	key = strings.ToLower(key)
	for _, marker := range sensitiveExtraKeys {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}

// sensitiveExtraFieldsChanged 只比较 extra_config 里的敏感字段（passphrase 等）是否变了，
// 非敏感字段（environment、readonly 之类）的增删改都不算；解析失败按变了处理（UpdateSecret 的
// normalizeSecret/mergeExtraConfig 已经在这之前校验过，这里只会在两边都是合法 JSON 对象时被比较）。
func sensitiveExtraFieldsChanged(existingConfig, nextConfig string) bool {
	existingFields, err := decodeExtraConfig(existingConfig)
	if err != nil {
		existingFields = map[string]any{}
	}
	nextFields, err := decodeExtraConfig(nextConfig)
	if err != nil {
		return true
	}
	for key, value := range nextFields {
		if sensitiveExtraKey(key) && !reflect.DeepEqual(value, existingFields[key]) {
			return true
		}
	}
	for key := range existingFields {
		if _, ok := nextFields[key]; !ok && sensitiveExtraKey(key) {
			return true
		}
	}
	return false
}

// errExtraConfigNotObject extra_config 不是一个 JSON 对象（解析失败、是数组或标量、或对象后面还有别的内容）。
var errExtraConfigNotObject = errors.New("extra_config 不是 JSON 对象")

// decodeExtraConfig 解析 extra_config（保留数字原样），整段必须恰好是一个 JSON 对象。
func decodeExtraConfig(raw string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, errExtraConfigNotObject
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errExtraConfigNotObject
	}
	return object, nil
}

// redactExtraConfig 把 extra_config 里敏感项（口令、密码、令牌等，含嵌套对象与数组里的）的值替换为占位，只读接口不回显它们；
// 机器调用方通过各自的专用方法（如交易模块的 GetExchangeCredential）读取明文。无法解析为 JSON 对象时整体隐藏。
func redactExtraConfig(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	object, err := decodeExtraConfig(raw)
	if err != nil {
		return maskedExtraValue
	}
	redactValue(object)
	redacted, err := json.Marshal(object)
	if err != nil {
		return maskedExtraValue
	}
	return string(redacted)
}

func redactValue(value any) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if sensitiveExtraKey(key) {
				node[key] = maskedExtraValue
				continue
			}
			redactValue(child)
		}
	case []any:
		for _, child := range node {
			redactValue(child)
		}
	}
}

var errUnresolvedMask = errors.New("extra_config 中的敏感项已脱敏且无法确定对应的原值，请重新填写这些凭据")

// mergeExtraConfig 用提交的 extra_config 替换原值；提交值里仍是脱敏占位的敏感项沿用原值，避免保存时把口令改成占位。
// 提交值必须是 JSON 对象，否则报错。
// 数组元素没有稳定标识：只有数组长度不变且元素的非敏感内容与原值逐项一致时才按位置沿用；删除、插入、重排后
// 无法确定对应关系，返回错误让用户重新填写，不能把别的元素的凭据存进来。
func mergeExtraConfig(existing, submitted string) (string, error) {
	next, err := decodeExtraConfig(submitted)
	if err != nil {
		return "", err
	}
	previous, _ := decodeExtraConfig(existing)
	if err := mergeValue(next, previous); err != nil {
		return "", err
	}
	merged, err := json.Marshal(next)
	if err != nil {
		return "", fmt.Errorf("序列化 extra_config 失败: %w", err)
	}
	return string(merged), nil
}

func mergeValue(next, previous any) error {
	switch node := next.(type) {
	case map[string]any:
		old, _ := previous.(map[string]any)
		for key, child := range node {
			if sensitiveExtraKey(key) {
				if text, ok := child.(string); ok && text == maskedExtraValue {
					value, exists := old[key]
					if !exists {
						return errUnresolvedMask
					}
					node[key] = value
				}
				continue
			}
			if err := mergeValue(child, old[key]); err != nil {
				return err
			}
		}
	case []any:
		old, _ := previous.([]any)
		for index, child := range node {
			if index < len(old) && len(node) == len(old) && reflect.DeepEqual(stripSensitive(child), stripSensitive(old[index])) {
				if err := mergeValue(child, old[index]); err != nil {
					return err
				}
				continue
			}
			if containsMask(child) {
				return errUnresolvedMask
			}
		}
	}
	return nil
}

// stripSensitive 返回去掉敏感项（脱敏占位或明文）后的值，用来判断数组元素是否与原值是同一个元素。
func stripSensitive(value any) any {
	switch node := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(node))
		for key, child := range node {
			if !sensitiveExtraKey(key) {
				out[key] = stripSensitive(child)
			}
		}
		return out
	case []any:
		out := make([]any, len(node))
		for index, child := range node {
			out[index] = stripSensitive(child)
		}
		return out
	}
	return value
}

func containsMask(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if sensitiveExtraKey(key) {
				if text, ok := child.(string); ok && text == maskedExtraValue {
					return true
				}
				continue
			}
			if containsMask(child) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if containsMask(child) {
				return true
			}
		}
	}
	return false
}
