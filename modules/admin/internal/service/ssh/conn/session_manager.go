package conn

import (
	"context"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// SessionManager SSH 会话管理器
type SessionManager struct {
	clients sync.Map // sessionID -> *SSHConn
}

// NewSessionManager 创建会话管理器
func NewSessionManager() *SessionManager {
	return &SessionManager{}
}

// Store 存储会话
func (m *SessionManager) Store(sessionID string, conn *SSHConn) {
	m.clients.Store(sessionID, conn)
}

// Load 加载会话
func (m *SessionManager) Load(sessionID string) (*SSHConn, bool) {
	cli, ok := m.clients.Load(sessionID)
	if !ok || cli == nil {
		return nil, false
	}
	conn, ok := cli.(*SSHConn)
	return conn, ok
}

// Delete 删除会话并关闭连接
func (m *SessionManager) Delete(sessionID string) {
	defer func() {
		if err := recover(); err != nil {
			log.Errorf("[SessionManager] Delete panic: %v", err)
		}
	}()

	cli, ok := m.clients.LoadAndDelete(sessionID)
	if !ok || cli == nil {
		return
	}

	conn, ok := cli.(*SSHConn)
	if !ok || conn == nil {
		return
	}
	conn.Close()
}

// DeleteByHost 关闭并删除某台主机上的全部会话，返回关闭的数量。
func (m *SessionManager) DeleteByHost(hostID string) int {
	var ids []string
	m.Range(func(sessionID string, conn *SSHConn) bool {
		if conn.Target.HostID == hostID {
			ids = append(ids, sessionID)
		}
		return true
	})
	for _, id := range ids {
		m.Delete(id)
	}
	return len(ids)
}

// Range 遍历所有会话
func (m *SessionManager) Range(fn func(sessionID string, conn *SSHConn) bool) {
	m.clients.Range(func(key, value any) bool {
		sessionID, ok := key.(string)
		if !ok {
			return true
		}
		conn, ok := value.(*SSHConn)
		if !ok {
			return true
		}
		return fn(sessionID, conn)
	})
}

// Count 在线会话数量
func (m *SessionManager) Count() int {
	count := 0
	m.clients.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

// StartCleanupTimer 启动定时清理不活跃会话；每次清理是一轮，从 base 起步各设一个追踪号
func (m *SessionManager) StartCleanupTimer(base context.Context, interval, maxIdle time.Duration) {
	go func() {
		for {
			time.Sleep(interval)
			m.cleanInactiveSessions(tracecontext.Start(base, ""), maxIdle)
		}
	}()
}

// cleanInactiveSessions 清理不活跃会话
func (m *SessionManager) cleanInactiveSessions(ctx context.Context, maxIdle time.Duration) {
	defer func() {
		if err := recover(); err != nil {
			log.ErrorContextf(ctx, "[SessionManager] cleanInactiveSessions panic: %v", err)
		}
	}()

	now := time.Now()
	m.Range(func(sessionID string, conn *SSHConn) bool {
		if last := conn.LastActive(); last.Add(maxIdle).Before(now) {
			log.InfoContextf(ctx, "[SessionManager] 清理不活跃会话: %s (最后活跃: %s)", sessionID, last.Format("2006-01-02 15:04:05"))
			m.Delete(sessionID)
		}
		return true
	})
}
