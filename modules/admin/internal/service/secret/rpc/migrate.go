package rpc

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/admin/internal/service/auth"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/dao"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/model"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"gorm.io/gorm"

	"trpc.group/trpc-go/trpc-go/log"
)

// exportPageSize 是导出时分页读取密钥的批量。
const exportPageSize = 200

// ExportSecrets 把全部用户密钥（含明文）加密成迁移包，方便迁移到另一套环境。主机 SSH 凭据与 EventBus 角色令牌
// 属于本环境、不在 t_secrets 里，不会被导出。调用权限由服务目录控制（console 与 moox-cli）。
func (s *Service) ExportSecrets(ctx context.Context, req *pb.ExportSecretsReq) (*pb.ExportSecretsRsp, error) {
	actor := migrationActor(ctx)
	if utf8.RuneCountInString(req.GetPassphrase()) < minPassphraseRunes {
		return &pb.ExportSecretsRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, errWeakPassphrase.Error())}, nil
	}
	records, err := s.allSecrets(ctx)
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] ExportSecrets list failed: %v", err)
		return &pb.ExportSecretsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "读取密钥失败")}, nil
	}
	items := make([]bundleSecret, 0, len(records))
	for _, record := range records {
		items = append(items, bundleSecret{
			SecretID: record.SecretID, Name: record.Name, Description: record.Description, Category: record.Category,
			Provider: record.Provider, SecretType: record.SecretType, KeyID: record.KeyID, SecretValue: record.SecretValue,
			ExtraConfig: record.ExtraConfig, Status: record.Status,
		})
	}
	bundle, err := sealBundle(items, req.GetPassphrase(), time.Now())
	if err != nil {
		log.ErrorContextf(ctx, "[Secret] ExportSecrets seal failed: %v", err)
		return &pb.ExportSecretsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "生成迁移包失败")}, nil
	}
	log.InfoContextf(ctx, "[Secret] ExportSecrets actor=%s count=%d", actor, len(items))
	return &pb.ExportSecretsRsp{RetInfo: retOK(), Bundle: bundle, Count: int32(len(items))}, nil
}

// ImportSecrets 用导出口令解开迁移包并逐个导入：保留原 secret_id，引用它的配置（交易账户、云账户等）迁移后仍然有效。
// 同一 secret_id 已存在时按 overwrite 覆盖或跳过；单个密钥失败不影响其余，结果里列出原因。
// 调用权限由服务目录控制（console 与 moox-cli）。
func (s *Service) ImportSecrets(ctx context.Context, req *pb.ImportSecretsReq) (*pb.ImportSecretsRsp, error) {
	actor := migrationActor(ctx)
	items, err := openBundle(req.GetBundle(), req.GetPassphrase())
	if err != nil {
		var known bool
		for _, expected := range []error{errBundleInvalid, errBundleDecrypt, errEmptyPassphrase} {
			known = known || errors.Is(err, expected)
		}
		if !known {
			log.ErrorContextf(ctx, "[Secret] ImportSecrets open failed: %v", err)
			return &pb.ImportSecretsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "解开迁移包失败")}, nil
		}
		return &pb.ImportSecretsRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, err.Error())}, nil
	}
	rsp := &pb.ImportSecretsRsp{RetInfo: retOK()}
	for _, item := range items {
		label := strings.TrimSpace(item.Name)
		if label == "" {
			label = item.SecretID
		}
		record, reason := importRecord(item)
		if reason != "" {
			rsp.Failed = append(rsp.Failed, label+"："+reason)
			continue
		}
		action, reason := s.importOneSecret(ctx, record, req.GetOverwrite(), actor)
		switch action {
		case "skipped":
			rsp.Skipped = append(rsp.Skipped, label)
		case "updated":
			rsp.Updated++
		case "created":
			rsp.Created++
		default:
			rsp.Failed = append(rsp.Failed, label+"："+reason)
		}
	}
	log.InfoContextf(ctx, "[Secret] ImportSecrets actor=%s total=%d created=%d updated=%d skipped=%d failed=%d overwrite=%t",
		actor, len(items), rsp.Created, rsp.Updated, len(rsp.Skipped), len(rsp.Failed), req.GetOverwrite())
	if len(rsp.Failed) > 0 {
		// moox-cli 装后自动导入失败时不在终端列名称，只提示查看 Admin 日志；这里记下名称与原因（不含密钥值）。
		log.WarnContextf(ctx, "[Secret] ImportSecrets 导入失败的密钥：%s", strings.Join(rsp.Failed, "；"))
	}
	return rsp, nil
}

// migrationActor 返回导出或导入的操作者标识：管理台登录请求取用户名（无用户名时取用户 ID），
// 无登录身份时记为服务目录放行的非登录调用方 moox-cli。
func migrationActor(ctx context.Context) string {
	if userID, username, err := auth.GetUserInfoFromCtx(ctx); err == nil {
		if username != "" {
			return username
		}
		if userID != "" {
			return userID
		}
	}
	return servicecatalog.OperatorMooxCLI
}

// allSecrets 分页读出全部密钥的明文，按 secret_id 去重。
func (s *Service) allSecrets(ctx context.Context) ([]model.Secret, error) {
	var out []model.Secret
	seen := make(map[string]struct{})
	for offset := 0; ; offset += exportPageSize {
		page, total, err := s.store.List(ctx, offset, exportPageSize, &dao.SecretFilters{})
		if err != nil {
			return nil, err
		}
		for _, record := range page {
			if _, ok := seen[record.SecretID]; ok {
				continue
			}
			seen[record.SecretID] = struct{}{}
			out = append(out, record)
		}
		if len(page) < exportPageSize || int64(offset+exportPageSize) >= total {
			return out, nil
		}
	}
}

// importRecord 校验迁移包里的一个密钥并转成待写入的记录；不合法时返回原因。
func importRecord(item bundleSecret) (*model.Secret, string) {
	record := &model.Secret{
		SecretID: strings.TrimSpace(item.SecretID), Name: item.Name, Description: item.Description,
		Category: item.Category, Provider: item.Provider, SecretType: item.SecretType, KeyID: item.KeyID,
		SecretValue: item.SecretValue, ExtraConfig: item.ExtraConfig, Status: item.Status,
	}
	switch {
	case record.SecretValue == "":
		return nil, "密钥值为空"
	case isMaskedSecret(record.SecretValue):
		return nil, "密钥值是脱敏后的值"
	}
	if err := normalizeSecret(record); err != nil {
		return nil, err.Error()
	}
	if record.SecretID == "" {
		record.SecretID = dao.GenerateSecretID()
	}
	return record, ""
}

// importOneSecret 在单次持锁周期内完成查询、Hyperliquid 唯一性校验与写入（Create/Update），杜绝查重到落库间的 TOCTOU 竞态。
func (s *Service) importOneSecret(ctx context.Context, record *model.Secret, overwrite bool, actor string) (string, string) {
	s.hyperliquidMu.Lock()
	defer s.hyperliquidMu.Unlock()

	existing, err := s.store.FindByID(ctx, record.SecretID)
	switch {
	case err == nil && !overwrite:
		return "skipped", ""
	case err == nil:
		if isHyperliquidSecret(record) && record.Status == "active" {
			identity, ok := extractHyperliquidIdentity(record.ExtraConfig)
			if !ok {
				return "failed", "Hyperliquid 密钥配置无效"
			}
			if err := s.checkHyperliquidUniqueness(ctx, identity, record.SecretValue, existing.SecretID); err != nil {
				return "failed", err.Error()
			}
		}
		existing.Name, existing.Description, existing.Category, existing.Provider = record.Name, record.Description, record.Category, record.Provider
		existing.SecretType, existing.KeyID, existing.SecretValue = record.SecretType, record.KeyID, record.SecretValue
		existing.ExtraConfig, existing.Status = record.ExtraConfig, record.Status
		if err := s.store.Update(ctx, existing); err != nil {
			log.ErrorContextf(ctx, "[Secret] ImportSecrets update %s failed: %v", record.SecretID, err)
			return "failed", "覆盖失败"
		}
		return "updated", ""
	case errors.Is(err, gorm.ErrRecordNotFound):
		if isHyperliquidSecret(record) && record.Status == "active" {
			identity, ok := extractHyperliquidIdentity(record.ExtraConfig)
			if !ok {
				return "failed", "Hyperliquid 密钥配置无效"
			}
			if err := s.checkHyperliquidUniqueness(ctx, identity, record.SecretValue, ""); err != nil {
				return "failed", err.Error()
			}
		}
		record.Creator = actor
		if err := s.store.Create(ctx, record); err != nil {
			log.ErrorContextf(ctx, "[Secret] ImportSecrets create %s failed: %v", record.SecretID, err)
			return "failed", "创建失败"
		}
		return "created", ""
	default:
		log.ErrorContextf(ctx, "[Secret] ImportSecrets lookup %s failed: %v", record.SecretID, err)
		return "failed", "查询失败"
	}
}
