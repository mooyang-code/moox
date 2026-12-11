package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	mooxsecurity "github.com/mooyang-code/moox/packages/security"
	"gorm.io/gorm"
)

const maxBcryptPasswordBytes = 72

func isAdminUserCommand(args []string) bool {
	return len(args) > 1 && args[1] == "user"
}

func runAdminUserCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) < 2 || args[0] != "user" {
		return errors.New("expected user subcommand")
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	fs := flag.NewFlagSet("user "+args[1], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := defaultInitDBPath
	username := ""
	passwordStdin := false
	fs.StringVar(&dbPath, "db-path", dbPath, "SQLite database path")
	fs.StringVar(&username, "username", "", "admin username")
	fs.BoolVar(&passwordStdin, "password-stdin", false, "read password from stdin")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected user arguments: %s", strings.Join(fs.Args(), " "))
	}
	// 用户名按公共包的口径校验：写进去的管理员必须是登录接口也接受的用户名，否则登录不进去。
	username = strings.TrimSpace(username)
	if err := mooxsecurity.ValidateTextField(username, "用户名"); err != nil {
		return err
	}
	if !passwordStdin {
		return errors.New("--password-stdin is required")
	}
	password, err := readStdinPassword(stdin)
	if err != nil {
		return err
	}
	if err := ensureAdminSchema(dbPath); err != nil {
		return err
	}
	db, err := openAdminCLIDB(dbPath)
	if err != nil {
		return err
	}
	defer closeAdminCLIDB(db)

	switch args[1] {
	case "apply":
		return applyAdminUser(db, username, password, stdout)
	case "set-password":
		return setAdminPassword(db, username, password, stdout)
	default:
		return fmt.Errorf("unknown user subcommand %q", args[1])
	}
}

func readStdinPassword(stdin io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBcryptPasswordBytes+2))
	if err != nil {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	password := strings.TrimSuffix(string(raw), "\n")
	if password == "" {
		return "", errors.New("password cannot be empty")
	}
	if len([]byte(password)) > maxBcryptPasswordBytes {
		return "", errors.New("password must not exceed 72 bytes")
	}
	return password, nil
}

// applyAdminUser 让唯一的管理员与传入的用户名、密码一致：表里没有就建，有就覆盖用户名与密码。
// 每次部署控制机都执行，以秘密文件（配置页填的值）为准，重装、更新时用户不用再单独改密码。
// 按全表取而不是按用户名查：秘密文件里的用户名改过之后是改名，而不是再建一个管理员（系统只有一个超级用户）。
// 已登录的会话不受影响，下次登录用新值。
func applyAdminUser(db *gorm.DB, username, password string, stdout io.Writer) error {
	hash, err := mooxsecurity.HashPassword(password)
	if err != nil {
		return err
	}
	var existing []string
	if err := db.Table("t_users").Order("c_id").Limit(1).Pluck("c_user_id", &existing).Error; err != nil {
		return fmt.Errorf("find admin user: %w", err)
	}
	action := "updated"
	if len(existing) > 0 {
		result := db.Exec(`UPDATE t_users SET c_username = ?, c_password_hash = ?, c_mtime = ? WHERE c_user_id = ?`, username, hash, time.Now().UnixMilli(), existing[0])
		if result.Error != nil {
			return fmt.Errorf("update admin user: %w", result.Error)
		}
	} else {
		result := db.Exec(`INSERT INTO t_users (c_user_id, c_username, c_password_hash) VALUES (?, ?, ?)`, uuid.NewString(), username, hash)
		if result.Error != nil {
			return fmt.Errorf("create admin user: %w", result.Error)
		}
		action = "created"
	}
	return json.NewEncoder(stdout).Encode(map[string]any{
		"status": "ok", "command": "user.apply", "action": action, "username": username,
	})
}

// setAdminPassword 改一个已有管理员的密码（从 stdin 读）；已登录的会话不受影响，下次登录用新密码。
// moox-cli setup set-password 用它改线上并同步本机秘密文件；不改秘密文件的话，下次部署控制机会按秘密文件改回去。
func setAdminPassword(db *gorm.DB, username, password string, stdout io.Writer) error {
	hash, err := mooxsecurity.HashPassword(password)
	if err != nil {
		return err
	}
	result := db.Exec(`UPDATE t_users SET c_password_hash = ?, c_mtime = ? WHERE c_username = ?`, hash, time.Now().UnixMilli(), username)
	if result.Error != nil {
		return fmt.Errorf("update admin password: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("管理员 %q 不存在", username)
	}
	return json.NewEncoder(stdout).Encode(map[string]any{
		"status": "ok", "command": "user.set-password", "action": "updated", "username": username,
	})
}
