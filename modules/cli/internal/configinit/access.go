package configinit

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

// MaskedValue 是密钥类配置在 config get 里的替身。
const MaskedValue = "***"

var secretKeyPattern = regexp.MustCompile(`(?i)(password|passphrase|secret|token|api_key|access_key|private_key)`)

// secretsVisibleKeys 是秘密文件里默认就能看到的键：不是秘密，用来辨认是哪一项。其余的值（密码、密钥等）
// 在秘密文件里一律打码，加 --reveal 才明文。
var secretsVisibleKeys = map[string]bool{"username": true}

// isSecretKey 判断 moox.toml 里的键名是不是密钥类（路径类的 *_file、*_path 不算）。
func isSecretKey(key string) bool {
	k := strings.ToLower(key)
	if strings.HasSuffix(k, "_file") || strings.HasSuffix(k, "_path") {
		return false
	}
	return secretKeyPattern.MatchString(k)
}

// isSecretsFile 判断路径指向的是不是秘密文件：只有它加密保存、按秘密文件的格式校验。
func isSecretsFile(path string) bool { return filepath.Base(path) == topology.SecretsFileName }

// secretSectionHint 是在 moox.toml 里找秘密段时的提示：这些段在同目录的秘密文件里。
func secretSectionHint(path, target string) string {
	if isSecretsFile(path) {
		return ""
	}
	switch strings.SplitN(target, ".", 2)[0] {
	case "admin", "tencent_cloud", "notification":
		return "；它在同目录的 " + topology.SecretsFileName + " 里，加 --secrets 或加 --file " + topology.SecretsPathFor(path)
	}
	return ""
}

// loadPlain 在本机读取 moox.toml 或 moox.secrets.toml；加密的先解开。
func loadPlain(path string, keys configcrypt.KeyStore) (raw, plain []byte, err error) {
	if keys == nil {
		keys = configcrypt.Default()
	}
	if raw, err = readConfigFile(path, isSecretsFile(path)); err != nil {
		return nil, nil, err
	}
	if !configcrypt.IsEncrypted(raw) {
		return raw, raw, nil
	}
	if plain, err = configcrypt.Decrypt(raw, keys); err != nil {
		return nil, nil, fmt.Errorf("解不开 %s：%w", path, err)
	}
	return raw, plain, nil
}

// GetConfig 读取 moox.toml 或 moox.secrets.toml 里某个路径（点号分隔，数组用序号，空路径取整份）的值。
// 密钥类的键默认返回 "***"，reveal 为 true 才返回明文。
func GetConfig(path, target string, reveal bool, keys configcrypt.KeyStore) (any, error) {
	_, plain, err := loadPlain(path, keys)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if _, err := toml.Decode(string(plain), &doc); err != nil {
		return nil, fmt.Errorf("%s 不是合法的 TOML", filepath.Base(path))
	}
	var node any = doc
	target = strings.TrimSpace(target)
	if target != "" {
		for _, seg := range strings.Split(target, ".") {
			switch cur := node.(type) {
			case map[string]any:
				next, ok := cur[seg]
				if !ok {
					return nil, fmt.Errorf("%s 里没有 %s（可用的键：%s）%s", filepath.Base(path), target, strings.Join(sortedKeys(cur), "、"), secretSectionHint(path, target))
				}
				node = next
			case []map[string]any:
				i, err := strconv.Atoi(seg)
				if err != nil || i < 0 || i >= len(cur) {
					return nil, fmt.Errorf("%s 是数组（共 %d 项），要用 0～%d 的序号", target, len(cur), len(cur)-1)
				}
				node = cur[i]
			case []any:
				i, err := strconv.Atoi(seg)
				if err != nil || i < 0 || i >= len(cur) {
					return nil, fmt.Errorf("%s 是数组（共 %d 项），要用 0～%d 的序号", target, len(cur), len(cur)-1)
				}
				node = cur[i]
			default:
				return nil, fmt.Errorf("%s 是单个值，下面没有 %s", target, seg)
			}
		}
	}
	if reveal {
		return node, nil
	}
	last := target
	if i := strings.LastIndex(target, "."); i >= 0 {
		last = target[i+1:]
	}
	return maskSecrets(node, last, isSecretsFile(path)), nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// maskSecrets 给值打码：秘密文件（secretsFile）里除 secretsVisibleKeys 外一律打码；moox.toml 里只给密钥类键名打码。
// 空值不打码（看得出没填）。
func maskSecrets(node any, key string, secretsFile bool) any {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = maskSecrets(child, k, secretsFile)
		}
		return out
	case []map[string]any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = maskSecrets(child, key, secretsFile)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = maskSecrets(child, key, secretsFile)
		}
		return out
	default:
		secret := isSecretKey(key)
		if secretsFile {
			secret = !secretsVisibleKeys[strings.ToLower(key)]
		}
		if secret && fmt.Sprint(v) != "" {
			return MaskedValue
		}
		return node
	}
}

// SetConfigReport 是 config set 的结果；不含任何配置值。
type SetConfigReport struct {
	Path       string `json:"path"`
	Key        string `json:"key"`
	Changed    bool   `json:"changed"`
	Valid      bool   `json:"valid"`
	Written    bool   `json:"written"`
	Backup     string `json:"backup,omitempty"`
	NextAction string `json:"next_action,omitempty"`
}

// SetConfig 改 moox.toml 或 moox.secrets.toml 里一个已有的单值键。target 写成 表名.键（根部的键直接写键），
// 新值按原来那个值的类型写入（原来是数字、布尔就写成数字、布尔，原来是字符串就加引号，首尾空格原样保留）。
// 只改那一行，注释与其余内容原样保留；
// 改后按这份文件的格式校验，通过且 write 为 true 才备份并写回：moox.toml 是普通的明文读写，秘密文件重新加密。
func SetConfig(path, target, value string, write bool, keys configcrypt.KeyStore, now func() time.Time) (SetConfigReport, error) {
	report := SetConfigReport{Path: path, Key: target}
	if now == nil {
		now = time.Now
	}
	if keys == nil {
		keys = configcrypt.Default()
	}
	raw, plain, err := loadPlain(path, keys)
	if err != nil {
		return report, err
	}
	table, key := "", strings.TrimSpace(target)
	if i := strings.LastIndex(key, "."); i >= 0 {
		table, key = key[:i], key[i+1:]
	}
	if key == "" {
		return report, errors.New("config set 需要写成 表名.键=值，例如 hosts.storage.label=存储机")
	}
	edited, err := setScalarKey(plain, table, key, value, structuralAdvice(path))
	if err != nil {
		return report, fmt.Errorf("%w%s", err, secretSectionHint(path, target))
	}
	if isSecretsFile(path) {
		if _, err = topology.ParseSecrets(edited); err != nil {
			return report, fmt.Errorf("改写后的配置校验没有通过，未写回：%w", err)
		}
	} else {
		if _, err = topology.Parse(edited); err != nil {
			return report, fmt.Errorf("改写后的配置校验没有通过，未写回：%w", err)
		}
	}
	report.Changed = !bytes.Equal(edited, plain)
	report.Valid = true
	if !write || !report.Changed {
		if report.Changed {
			report.NextAction = "确认无误后加 --yes 写回"
		}
		return report, nil
	}
	backup, err := backupAndReplace(path, raw, edited, keys, now)
	if err != nil {
		return report, err
	}
	report.Backup, report.Written = backup, true
	return report, nil
}

// UnsetConfigReport 是 config unset 的结果；不含任何配置值。
type UnsetConfigReport struct {
	Path       string   `json:"path"`
	Keys       []string `json:"keys"`
	Valid      bool     `json:"valid"`
	Written    bool     `json:"written"`
	Backup     string   `json:"backup,omitempty"`
	NextAction string   `json:"next_action,omitempty"`
}

// UnsetConfig 删掉 moox.toml 或 moox.secrets.toml 里若干已有的单值键。targets 里每项写成 表名.键
// （根部的键直接写键名），只删那一行，注释与其余内容原样保留。
// 全部删完之后才按这份文件的格式校验一次：一组已取消的字段只删一半时配置往往仍然过不了校验，
// 分几次删就谁也写不回去。校验通过且 write 为 true 才备份并写回：moox.toml 写明文，秘密文件重新加密。
func UnsetConfig(path string, targets []string, write bool, keys configcrypt.KeyStore, now func() time.Time) (UnsetConfigReport, error) {
	report := UnsetConfigReport{Path: path}
	if now == nil {
		now = time.Now
	}
	if keys == nil {
		keys = configcrypt.Default()
	}
	if len(targets) == 0 {
		return report, errors.New("config unset 至少要给一个路径，例如 storage_retention.spaces.stockus.30m")
	}
	raw, plain, err := loadPlain(path, keys)
	if err != nil {
		return report, err
	}
	edited, seen := plain, map[string]bool{}
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if strings.Contains(target, "=") {
			return report, errors.New("config unset 只写路径、不带值，例如 storage_retention.spaces.stockus.30m")
		}
		table, key := "", target
		if i := strings.LastIndex(key, "."); i >= 0 {
			table, key = key[:i], key[i+1:]
		}
		if key == "" {
			return report, errors.New("config unset 需要写成 表名.键，例如 storage_retention.spaces.stockus.30m")
		}
		if seen[target] {
			return report, fmt.Errorf("路径 %s 写了两次", target)
		}
		seen[target] = true
		report.Keys = append(report.Keys, target)
		if edited, err = unsetScalarKey(edited, table, key, structuralAdvice(path)); err != nil {
			return report, fmt.Errorf("%w%s", err, secretSectionHint(path, target))
		}
	}
	if isSecretsFile(path) {
		_, err = topology.ParseSecrets(edited)
	} else {
		_, err = topology.Parse(edited)
	}
	if err != nil {
		return report, fmt.Errorf("删除后的配置校验没有通过，未写回：%w", err)
	}
	report.Valid = true
	if !write {
		report.NextAction = "确认无误后加 --yes 写回"
		return report, nil
	}
	backup, err := backupAndReplace(path, raw, edited, keys, now)
	if err != nil {
		return report, err
	}
	report.Backup, report.Written = backup, true
	return report, nil
}

// unsetScalarKey 删掉 [table] 里已有的 key 那一行（连同行尾注释）。advice 是拒绝时告诉用户去哪里改（按改的是哪一份文件给话）。
// 表或键不存在、表是 [[数组表]]、键的现值是数组或多行值时报错，不静默跳过：删不掉的键会在写回前的校验里再次拦住整次修改，
// 静默成功只会让人以为已经删干净了。键上方的注释不动。
func unsetScalarKey(plain []byte, table, key, advice string) ([]byte, error) {
	blocks := splitBlocks(strings.Split(string(plain), "\n"))
	found := false
	for bi := range blocks {
		b := &blocks[bi]
		if b.header != table {
			continue
		}
		if b.array {
			return nil, fmt.Errorf("[[%s]] 是数组表，config unset 不能删%s", table, advice)
		}
		found = true
		for i := range b.lines {
			k, old, ok := keyValue(b.lines[i])
			if !ok || k != key {
				continue
			}
			if valueEnd(b.lines, i) != i || strings.HasPrefix(strings.TrimSpace(old), "[") || strings.HasPrefix(strings.TrimSpace(old), "{") {
				return nil, fmt.Errorf("%s 的现值是数组或多行值，config unset 不能删%s", joinPath(table, key), advice)
			}
			b.lines = append(b.lines[:i], b.lines[i+1:]...)
			var out []string
			for _, blk := range blocks {
				out = append(out, blk.lines...)
			}
			return []byte(strings.Join(out, "\n")), nil
		}
	}
	if !found {
		return nil, fmt.Errorf("文件里没有 [%s]；config unset 只删已有的键", table)
	}
	return nil, fmt.Errorf("[%s] 里没有 %s；config unset 只删已有的键", table, key)
}

// backupAndReplace 备份原文件，再把新内容写回（秘密文件加密后写）；写回前确认文件没被别人改过。
func backupAndReplace(path string, raw, edited []byte, keys configcrypt.KeyStore, now func() time.Time) (string, error) {
	current, err := readConfigFile(path, isSecretsFile(path))
	if err != nil {
		return "", err
	}
	if sha256.Sum256(current) != sha256.Sum256(raw) {
		return "", fmt.Errorf("%s 在修改过程中被改动过，未写回；请重新运行", filepath.Base(path))
	}
	backup := fmt.Sprintf("%s.bak-%s", path, now().Format("20060102150405"))
	if err := writeExclusive(backup, raw); err != nil {
		return "", err
	}
	data := edited
	if isSecretsFile(path) {
		if data, err = configcrypt.Encrypt(edited, keys); err != nil {
			return "", fmt.Errorf("加密失败：%w", err)
		}
	}
	if err := replaceFile(path, data); err != nil {
		return "", err
	}
	return backup, nil
}

// structuralAdvice 是 config set 改不了时的去处。两条路都走得通：moox.toml 是明文，直接编辑；
// 秘密文件是加密的，没法手工编辑，要么改名备份后用 config init 重新生成（它拒绝覆盖已存在的文件），
// 要么自己写一份明文的 moox.secrets.toml 再用 config encrypt 加密（docs/部署与运维.md 的升级说明就是这么做的）。
func structuralAdvice(path string) string {
	if isSecretsFile(path) {
		return "；moox.secrets.toml 是加密的、没法手工编辑：这类结构性改动要么把两份文件改名备份后用 moox-cli config init 重新生成（它不覆盖已存在的文件），" +
			"要么自己写一份明文的 moox.secrets.toml 再用 moox-cli config encrypt 加密"
	}
	return "；moox.toml 是明文，这类改动直接编辑文件"
}

// setScalarKey 把 [table] 里已有的 key 的值换成 value（只换那一行，保留行尾注释）；
// 表或键不存在、表是 [[数组表]]、键的现值是数组时报错，不凭空创建。
// advice 是拒绝时告诉用户去哪里改（按改的是哪一份文件给话）。
func setScalarKey(plain []byte, table, key, value, advice string) ([]byte, error) {
	lines := strings.Split(string(plain), "\n")
	blocks := splitBlocks(lines)
	found := false
	for bi := range blocks {
		b := &blocks[bi]
		if b.header != table {
			continue
		}
		if b.array {
			return nil, fmt.Errorf("[[%s]] 是数组表，config set 不能改%s", table, advice)
		}
		found = true
		for i := range b.lines {
			k, old, ok := keyValue(b.lines[i])
			if !ok || k != key {
				continue
			}
			if valueEnd(b.lines, i) != i || strings.HasPrefix(strings.TrimSpace(old), "[") || strings.HasPrefix(strings.TrimSpace(old), "{") {
				return nil, fmt.Errorf("%s 的现值是数组或多行值，config set 不能改%s", joinPath(table, key), advice)
			}
			scalar, err := tomlScalarLike(old, value, advice)
			if err != nil {
				return nil, fmt.Errorf("%s %w", joinPath(table, key), err)
			}
			b.lines[i] = b.lines[i][:strings.Index(b.lines[i], "=")] + "= " + scalar + trailingComment(old)
			var out []string
			for _, blk := range blocks {
				out = append(out, blk.lines...)
			}
			return []byte(strings.Join(out, "\n")), nil
		}
	}
	if !found {
		return nil, fmt.Errorf("文件里没有 [%s]；config set 只改已有的表", table)
	}
	return nil, fmt.Errorf("[%s] 里没有 %s；config set 只改已有的键", table, key)
}

func joinPath(table, key string) string {
	if table == "" {
		return key
	}
	return table + "." + key
}

// notScalarError 是原值不是单值（日期、数组表等）时的说法，前面会补上键名。
func notScalarError(advice string) error {
	return fmt.Errorf("的现值不是单个的字符串、数字或布尔值，config set 不能改%s", advice)
}

// tomlScalarLike 把新值写成 TOML，类型取自原来那个值（old 是原来等号后面的原文，可能带行尾注释）：
// 原来是整数、小数、布尔就还写成整数、小数、布尔，新值对不上类型就报错；原来是字符串就加引号，首尾空格原样保留。
// 写出来的字面量再解析一遍，和新值不一致就不写回。报错不带值，秘密值不会出现在输出里。
func tomlScalarLike(old, value, advice string) (string, error) {
	current, err := decodeScalar(old)
	if err != nil {
		return "", notScalarError(advice)
	}
	var scalar string
	var want any
	switch current.(type) {
	case string:
		scalar, want = strconv.Quote(value), value
	case bool:
		if value != "true" && value != "false" {
			return "", errors.New("原来是布尔值，新值只能写 true 或 false")
		}
		scalar, want = value, value == "true"
	case int64:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return "", errors.New("原来是整数，新值不是整数（值不回显）")
		}
		scalar, want = strconv.FormatInt(n, 10), n
	case float64:
		f, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", errors.New("原来是小数，新值不是有限的小数（值不回显）")
		}
		scalar, want = strconv.FormatFloat(f, 'g', -1, 64), f
		if !strings.ContainsAny(scalar, ".eE") {
			scalar += ".0"
		}
	default:
		return "", notScalarError(advice)
	}
	// strconv.Quote 的 \a、\v 这些不是合法的 TOML 转义，靠回读兜住。
	back, err := decodeScalar(scalar)
	if err != nil || back != want {
		return "", errors.New("的新值写不成合法的 TOML（值不回显）")
	}
	return scalar, nil
}

// decodeScalar 用 TOML 解析器解出一个单值（value 可带行尾注释），用来判断原值类型、回读校验新值。
func decodeScalar(value string) (any, error) {
	var doc map[string]any
	if _, err := toml.Decode("v = "+value, &doc); err != nil {
		return nil, err
	}
	switch v := doc["v"].(type) {
	case string, bool, int64, float64:
		return v, nil
	default:
		return nil, errors.New("不是单个值")
	}
}

// trailingComment 取出值后面的行尾注释（含前导空格）；没有则为空。
// 基本字符串（"..."）里的 \" 不是结束引号：按它算会把 password = "ab\"cd#ef" 的 #ef" 当成行尾注释，
// 旧值的片段就跟着新值一起写回文件了。字面字符串（'...'）里没有转义，照原样找结束引号。
func trailingComment(old string) string {
	old = strings.TrimSpace(old)
	if len(old) > 0 && (old[0] == '"' || old[0] == '\'') {
		quote, rest := old[0], ""
		for i := 1; i < len(old); i++ {
			if quote == '"' && old[i] == '\\' {
				i++ // 跳过被转义的那个字符
				continue
			}
			if old[i] == quote {
				rest = old[i+1:]
				break
			}
		}
		// 没找到结束引号（值不完整）就当没有注释，不拿值里的内容拼行尾。
		old = rest
	}
	if i := strings.Index(old, "#"); i >= 0 {
		return "  " + strings.TrimSpace(old[i:])
	}
	return ""
}
