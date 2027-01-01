package jetstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	trpc "trpc.group/trpc-go/trpc-go"
)

// Client owns a NATS connection and its JetStream context.
type Client struct {
	nc  *nats.Conn
	js  nats.JetStreamContext
	cfg Config

	mu          sync.RWMutex
	reconnectMu sync.Mutex
	closed      bool
}

// Fork opens an independent NATS/JetStream connection using the same
// credentials and endpoint configuration. Long-lived consumers that must be
// failure-isolated should use a fork instead of sharing a connection whose
// reconnect can invalidate unrelated subscriptions.
func (c *Client) Fork(ctx context.Context, name string) (*Client, error) {
	if c == nil {
		return nil, ErrConnection
	}
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	cfg := c.cfg
	cfg.URLs = append([]string(nil), c.cfg.URLs...)
	c.mu.RUnlock()
	if strings.TrimSpace(name) != "" {
		cfg.Name = strings.TrimSpace(name)
	}
	return Connect(ctx, cfg)
}

func (c *Client) Ready() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.closed && c.nc != nil && c.nc.IsConnected()
}

// Reconnect replaces the underlying NATS connection with a fresh connection.
// It is intended for JetStream subscriptions that remain invalid after the
// server has restarted. The durable consumer is preserved on the server and
// callers can bind a new subscription after this method returns.
func (c *Client) Reconnect(ctx context.Context) error {
	if c == nil {
		return ErrConnection
	}
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return ErrClosed
	}
	cfg := c.cfg
	c.mu.RUnlock()

	replacement, err := Connect(ctx, cfg)
	if err != nil {
		return err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = replacement.Close()
		return ErrClosed
	}
	old := c.nc
	c.nc = replacement.nc
	c.js = replacement.js
	c.cfg = replacement.cfg
	c.mu.Unlock()
	if old != nil {
		old.Close()
	}
	return nil
}

func (c *Client) jetStream() (nats.JetStreamContext, error) {
	if c == nil {
		return nil, ErrConnection
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.js == nil {
		return nil, ErrClosed
	}
	return c.js, nil
}

func (c *Client) maxPayload() int {
	if c == nil {
		return defaultMaxPayload
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.MaxPayload
}

// NewDisconnected 返回一个尚未连接的客户端：发布直接返回连接错误，调用 Reconnect 连上后照常使用。
// 给 EventBus 不可用时也要先启动、之后再连的发布方用。
func NewDisconnected(cfg Config) *Client {
	return &Client{cfg: cfg.normalized()}
}

// Connect establishes a NATS connection and creates a JetStream context.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnection, err)
	}
	cfg = cfg.normalized()
	if (cfg.Credentials != "") && (cfg.Username != "" || cfg.Password != "") {
		return nil, fmt.Errorf("%w: configure either username/password or credentials, not both", ErrConnection)
	}
	if cfg.Password != "" && cfg.Username == "" {
		return nil, fmt.Errorf("%w: username is required when password is configured", ErrConnection)
	}
	if len(cfg.URLs) == 0 || strings.TrimSpace(strings.Join(cfg.URLs, ",")) == "" {
		return nil, fmt.Errorf("%w: at least one NATS URL is required", ErrConnection)
	}
	if cfg.TLSCAFile != "" && cfg.TLSCAPEMBase64 != "" {
		return nil, fmt.Errorf("%w: TLS CA file and embedded PEM are mutually exclusive", ErrConnection)
	}
	for _, rawURL := range cfg.URLs {
		parsed, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("%w: invalid NATS URL %q", ErrConnection, rawURL)
		}
		if !isLoopbackHost(parsed.Hostname()) && parsed.Scheme != "tls" {
			return nil, fmt.Errorf("%w: non-loopback NATS URL %q must use tls", ErrConnection, rawURL)
		}
		if !isLoopbackHost(parsed.Hostname()) && cfg.TLSCAFile == "" && cfg.TLSCAPEMBase64 == "" {
			return nil, fmt.Errorf("%w: non-loopback NATS URL %q requires TLS CA", ErrConnection, rawURL)
		}
	}
	var (
		lastErrMu   sync.Mutex
		observedErr error
	)
	recordObservedErr := func(err error) {
		if err == nil {
			return
		}
		lastErrMu.Lock()
		observedErr = err
		lastErrMu.Unlock()
	}
	getObservedErr := func() error {
		lastErrMu.Lock()
		defer lastErrMu.Unlock()
		return observedErr
	}

	opts := make([]nats.Option, 0, 15)
	if cfg.Name != "" {
		opts = append(opts, nats.Name(cfg.Name))
	}
	if cfg.Username != "" || cfg.Password != "" {
		opts = append(opts, nats.UserInfo(cfg.Username, cfg.Password))
	}
	if cfg.Credentials != "" {
		opts = append(opts, nats.UserCredentials(cfg.Credentials))
	}
	if cfg.TLSCAFile != "" {
		opts = append(opts, nats.RootCAs(cfg.TLSCAFile))
	}
	if cfg.TLSCAPEMBase64 != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(cfg.TLSCAPEMBase64)
		if err != nil {
			return nil, fmt.Errorf("%w: decode TLS CA PEM: %w", ErrConnection, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("%w: TLS CA PEM contains no certificates", ErrConnection)
		}
		opts = append(opts, nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}))
	}
	if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
		if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return nil, fmt.Errorf("%w: TLS certificate and key must be configured together", ErrConnection)
		}
		opts = append(opts, nats.ClientCert(cfg.TLSCertFile, cfg.TLSKeyFile))
	}
	if cfg.TLSCAFile != "" || cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
		opts = append(opts, nats.Secure())
	}
	if tlsHandshakeFirstRequired(cfg.URLs) {
		opts = append(opts, nats.TLSHandshakeFirst())
	}
	// RetryOnFailedConnect 开启时，首次建连失败（例如 TLS 证书校验失败）不会经由 DisconnectedErrCB，
	// 而是通过 ReconnectErrCB 异步上报，且重连循环在下一轮尝试开始时可能暂时把 nc.LastError() 清回 nil。
	// 这里统一捕获最近一次非空连接错误，确保超时退出时不会丢失真实根因。
	opts = append(opts,
		nats.ReconnectErrHandler(func(_ *nats.Conn, err error) {
			recordObservedErr(err)
		}),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			recordObservedErr(err)
			if cfg.AsyncErrorHandler != nil {
				cfg.AsyncErrorHandler(err)
			}
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			recordObservedErr(err)
			if cfg.ConnectionStateHandler != nil {
				cfg.ConnectionStateHandler(false, err)
			}
		}),
	)
	if handler := cfg.ConnectionStateHandler; handler != nil {
		opts = append(opts, nats.ReconnectHandler(func(*nats.Conn) { handler(true, nil) }))
	}
	reconnectBuffer := cfg.ReconnectBufferBytes
	if reconnectBuffer == 0 {
		reconnectBuffer = -1
	}
	opts = append(opts,
		nats.Timeout(cfg.ConnectTimeout),
		nats.RetryOnFailedConnect(true),
		nats.ReconnectWait(cfg.ReconnectWait),
		nats.MaxReconnects(cfg.MaxReconnects),
		nats.ReconnectBufSize(reconnectBuffer),
		nats.SetCustomDialer(newTrackingDialer(cfg.ConnectTimeout)),
		nats.PingInterval(20*time.Second),
	)

	connectCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > cfg.ConnectTimeout {
		var cancel context.CancelFunc
		connectCtx, cancel = context.WithTimeout(ctx, cfg.ConnectTimeout)
		defer cancel()
	}
	urls := strings.Join(cfg.URLs, ",")
	type result struct {
		nc  *nats.Conn
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		nc, err := nats.Connect(urls, opts...)
		if connectCtx.Err() != nil {
			if nc != nil {
				nc.Close()
			}
			return
		}
		select {
		case resultCh <- result{nc: nc, err: err}:
		case <-connectCtx.Done():
			if nc != nil {
				nc.Close()
			}
		}
	}()
	var res result
	select {
	case <-connectCtx.Done():
		return nil, fmt.Errorf("%w: %w", ErrConnection, connectCtx.Err())
	case res = <-resultCh:
	}
	if res.err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnection, res.err)
	}
	if res.nc == nil {
		return nil, fmt.Errorf("%w: nats connection is nil", ErrConnection)
	}
	// RetryOnFailedConnect can return a live Conn while the first handshake is
	// still RECONNECTING. Closing that Conn is what leaked CLOSE-WAIT sockets
	// on Host Agent: the reconnect loop dialed again after we already rejected
	// the client. Wait until CONNECTED or the connect deadline.
	for !res.nc.IsConnected() {
		recordObservedErr(res.nc.LastError())
		if res.nc.IsClosed() {
			lastErr := res.nc.LastError()
			if lastErr == nil {
				lastErr = getObservedErr()
			}
			return nil, fmt.Errorf("%w: initial NATS connection is not ready (status=%s last=%v)", ErrConnection, res.nc.Status(), lastErr)
		}
		select {
		case <-connectCtx.Done():
			status := res.nc.Status().String()
			lastErr := res.nc.LastError()
			res.nc.Close()
			if lastErr == nil {
				lastErr = getObservedErr()
			}
			if lastErr != nil {
				return nil, fmt.Errorf("%w: initial NATS connection is not ready (status=%s last=%v)", ErrConnection, status, lastErr)
			}
			return nil, fmt.Errorf("%w: initial NATS connection is not ready (status=%s)", ErrConnection, status)
		case <-time.After(20 * time.Millisecond):
		}
	}
	js, err := res.nc.JetStream()
	if err != nil {
		res.nc.Close()
		return nil, fmt.Errorf("%w: create jetstream context: %w", ErrConnection, err)
	}
	return &Client{nc: res.nc, js: js, cfg: cfg}, nil
}

func tlsHandshakeFirstRequired(urls []string) bool {
	for _, rawURL := range urls {
		parsed, err := url.Parse(strings.TrimSpace(rawURL))
		if err == nil && parsed.Scheme == "tls" {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	return host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"
}

// Close closes the client connection. Durable consumers are intentionally not deleted.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	nc := c.nc
	c.mu.Unlock()
	if nc != nil {
		nc.Close()
	}
	return nil
}

func (c *Client) DeleteConsumer(ctx context.Context, stream, durable string) error {
	js, err := c.jetStream()
	if err != nil {
		return err
	}
	if strings.TrimSpace(stream) == "" || strings.TrimSpace(durable) == "" {
		return fmt.Errorf("%w: stream and durable are required", ErrInvalidConsumer)
	}
	if err := js.DeleteConsumer(stream, durable, nats.Context(ctx)); err != nil && !errors.Is(err, nats.ErrConsumerNotFound) {
		return fmt.Errorf("%w: delete consumer %s/%s: %w", ErrInvalidConsumer, stream, durable, err)
	}
	return nil
}

func (c *Client) alive() error {
	if c == nil {
		return ErrConnection
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.nc == nil || c.js == nil {
		return ErrClosed
	}
	if c.nc.IsClosed() {
		return ErrClosed
	}
	return nil
}
