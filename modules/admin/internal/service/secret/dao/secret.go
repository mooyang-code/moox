package dao

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/model"
	mooxsecurity "github.com/mooyang-code/moox/packages/security"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

// ErrSecretNotFound 密钥不存在或已删除。
var ErrSecretNotFound = errors.New("secret not found or already deleted")

// ErrMaskedValue 密钥值包含脱敏字符，拒绝加密。
var ErrMaskedValue = errors.New("secret_value is a masked value, refusing to encrypt")

// ErrMissingEncryptionKey 未提供主密钥。
var ErrMissingEncryptionKey = errors.New("admin encryption key is not configured")

// encryptSecretFields 是 t_secrets 写入时统一的 AES-GCM 加密函数：
// 同时加密 c_secret_value 与 c_extra_config，拒绝脱敏占位串落库。
func encryptSecretFields(secret *model.Secret, encryptionKey string) error {
	if secret == nil {
		return errors.New("secret is nil")
	}
	if strings.TrimSpace(encryptionKey) == "" {
		return ErrMissingEncryptionKey
	}
	if secret.SecretValue != "" {
		if strings.Contains(secret.SecretValue, "•") {
			return ErrMaskedValue
		}
		encrypted, err := mooxsecurity.Encrypt(secret.SecretValue, encryptionKey)
		if err != nil {
			return err
		}
		secret.SecretValue = encrypted
	}
	extra := secret.ExtraConfig
	if strings.TrimSpace(extra) == "" {
		extra = "{}"
	}
	encryptedExtra, err := mooxsecurity.Encrypt(extra, encryptionKey)
	if err != nil {
		return err
	}
	secret.ExtraConfig = encryptedExtra
	return nil
}

// decryptSecretFields 是 t_secrets 读出时统一的 AES-GCM 解密函数：
// 同时解密 c_secret_value 与 c_extra_config。
func decryptSecretFields(secret *model.Secret, encryptionKey string) error {
	if secret == nil {
		return errors.New("secret is nil")
	}
	if strings.TrimSpace(encryptionKey) == "" {
		return ErrMissingEncryptionKey
	}
	if secret.SecretValue != "" {
		decrypted, err := mooxsecurity.Decrypt(secret.SecretValue, encryptionKey)
		if err != nil {
			return err
		}
		secret.SecretValue = decrypted
	}
	if secret.ExtraConfig != "" {
		decryptedExtra, err := mooxsecurity.Decrypt(secret.ExtraConfig, encryptionKey)
		if err != nil {
			return err
		}
		secret.ExtraConfig = decryptedExtra
	}
	return nil
}

// SecretDAO 用户密钥数据访问层（物理硬删除，显式传入主密钥）。
type SecretDAO struct {
	db            *gorm.DB
	encryptionKey string
}

// NewSecretDAO 创建 DAO 实例；encryptionKey 由启动期或离线工具显式传入。
func NewSecretDAO(db *gorm.DB, encryptionKey string) *SecretDAO {
	return &SecretDAO{db: db, encryptionKey: strings.TrimSpace(encryptionKey)}
}

// Create 创建密钥（拷贝后再加密，不原地污染调用方入参）。
func (d *SecretDAO) Create(ctx context.Context, secret *model.Secret) error {
	if secret == nil {
		return errors.New("secret is nil")
	}
	record := *secret
	if err := encryptSecretFields(&record, d.encryptionKey); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	record.CreateTime = now
	record.ModifyTime = now
	if err := d.db.WithContext(ctx).Create(&record).Error; err != nil {
		return err
	}
	secret.ID = record.ID
	secret.CreateTime = record.CreateTime
	secret.ModifyTime = record.ModifyTime
	return nil
}

// Update 更新密钥（拷贝后再加密，不原地污染调用方入参）。
func (d *SecretDAO) Update(ctx context.Context, secret *model.Secret) error {
	if secret == nil {
		return errors.New("secret is nil")
	}
	record := *secret
	if err := encryptSecretFields(&record, d.encryptionKey); err != nil {
		return err
	}
	record.ModifyTime = time.Now().UnixMilli()
	result := d.db.WithContext(ctx).Model(&record).Where("c_secret_id = ?", record.SecretID).
		Select("*").Omit("c_id", "c_ctime", "c_secret_id").Updates(&record)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSecretNotFound
	}
	secret.ModifyTime = record.ModifyTime
	return nil
}

// Delete 物理硬删除密钥。
func (d *SecretDAO) Delete(ctx context.Context, secretID string) error {
	result := d.db.WithContext(ctx).Where("c_secret_id = ?", secretID).Delete(&model.Secret{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSecretNotFound
	}
	return nil
}

// FindByID 根据唯一标识查询。
func (d *SecretDAO) FindByID(ctx context.Context, secretID string) (*model.Secret, error) {
	var secret model.Secret
	err := d.db.WithContext(ctx).Where("c_secret_id = ?", secretID).First(&secret).Error
	if err != nil {
		return nil, err
	}
	if err := decryptSecretFields(&secret, d.encryptionKey); err != nil {
		return nil, err
	}
	return &secret, nil
}

// List 分页查询密钥列表。
func (d *SecretDAO) List(ctx context.Context, offset, limit int, filters *SecretFilters) ([]model.Secret, int64, error) {
	var secrets []model.Secret
	var total int64

	db := d.db.WithContext(ctx).Model(&model.Secret{})
	db = d.applyFilters(db, filters)

	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	if err := db.Order("c_mtime desc").Offset(offset).Limit(limit).Find(&secrets).Error; err != nil {
		return nil, 0, err
	}

	for i := range secrets {
		if err := decryptSecretFields(&secrets[i], d.encryptionKey); err != nil {
			log.ErrorContextf(ctx, "[Secret DAO] 解密密钥 %s 的敏感字段失败: %v", secrets[i].SecretID, err)
			return nil, 0, fmt.Errorf("解密密钥 %s 失败: %w", secrets[i].SecretID, err)
		}
	}
	return secrets, total, nil
}

// SecretFilters 列表查询过滤条件。
type SecretFilters struct {
	Keyword  string
	Category string
	Provider string
	Status   string
}

func (d *SecretDAO) applyFilters(db *gorm.DB, f *SecretFilters) *gorm.DB {
	if f == nil {
		return db
	}
	if f.Keyword != "" {
		db = db.Where("c_name LIKE ? OR c_description LIKE ?", "%"+f.Keyword+"%", "%"+f.Keyword+"%")
	}
	if f.Category != "" {
		db = db.Where("c_category = ?", f.Category)
	}
	if f.Provider != "" {
		db = db.Where("lower(c_provider) = lower(?)", f.Provider)
	}
	if f.Status != "" {
		db = db.Where("c_status = ?", f.Status)
	}
	return db
}

// UpdateStatus 更新密钥状态。
func (d *SecretDAO) UpdateStatus(ctx context.Context, secretID, status string) error {
	result := d.db.WithContext(ctx).Model(&model.Secret{}).
		Where("c_secret_id = ?", secretID).
		Updates(map[string]any{"c_status": status, "c_mtime": time.Now().UnixMilli()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSecretNotFound
	}
	return nil
}

// GenerateSecretID 生成密钥唯一标识。
func GenerateSecretID() string {
	return uuid.New().String()
}
