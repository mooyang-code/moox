package gatewayclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayauth/authtest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/pool/connpool"
	"trpc.group/trpc-go/trpc-go/server"
	"trpc.group/trpc-go/trpc-go/transport"
)

func testCertificates(t *testing.T) (string, string, string) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test MooX CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	require.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"storage"}, Subject: pkix.Name{CommonName: "storage"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, rootKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	ca, cert, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	for name, block := range map[string]*pem.Block{ca: {Type: "CERTIFICATE", Bytes: rootDER}, cert: {Type: "CERTIFICATE", Bytes: leafDER}, keyPath: {Type: "PRIVATE KEY", Bytes: keyDER}} {
		require.NoError(t, os.WriteFile(name, pem.EncodeToMemory(block), 0o600))
	}
	return ca, cert, keyPath
}

func startWireServer(t *testing.T, listener net.Listener, credentials gatewayauth.Credentials, target string, expected ...CallMetadata) {
	t.Helper()
	svc := server.New(server.WithTransport(transport.NewServerTransport()), server.WithListener(listener), server.WithAddress(listener.Addr().String()), server.WithNetwork("tcp"), server.WithProtocol("trpc"), server.WithCurrentSerializationType(codec.SerializationTypeNoop), server.WithServiceName("trpc.moox.test.Gateway"))
	var mu sync.Mutex
	nonces := map[string]bool{}
	desc := &server.ServiceDesc{ServiceName: "trpc.moox.test.Gateway", HandlerType: ((*interface{})(nil)), Methods: []server.Method{{Name: "*", Func: func(_ interface{}, ctx context.Context, f server.FilterFunc) (interface{}, error) {
		request := &codec.Body{}
		filters, err := f(request)
		if err != nil {
			return nil, err
		}
		return filters.Filter(ctx, request, func(ctx context.Context, input interface{}) (interface{}, error) {
			message := codec.Message(ctx)
			headers := http.Header{}
			for key, value := range message.ServerMetaData() {
				headers.Set(key, string(value))
			}
			if len(expected) > 0 {
				want := expected[0]
				got := CallMetadata{SpaceID: headers.Get("X-Space-Id"), UserID: headers.Get("X-User-Id"), TraceID: headers.Get("X-Trace-Id")}
				if want != got {
					t.Errorf("wire metadata = %+v, want %+v", got, want)
				}
			}
			body := input.(*codec.Body).Data
			service, method, _ := strings.Cut(strings.TrimPrefix(message.ServerRPCName(), "/"), "/")
			claims, err := authtest.Verify(credentials, gatewayauth.Request{TargetNode: target, Callee: service, Func: method, Body: body}, headers, time.Now())
			if err != nil {
				return nil, err
			}
			mu.Lock()
			replayed := nonces[claims.Nonce]
			nonces[claims.Nonce] = true
			mu.Unlock()
			if replayed {
				t.Error("wire nonce was reused")
			}
			return &codec.Body{Data: body}, nil
		})
	}}}}
	require.NoError(t, svc.Register(desc, struct{}{}))
	go func() { _ = svc.Serve() }()
	t.Cleanup(func() { _ = svc.Close(nil) })
}

func TestRealTRPCForwardsTrustedMetadataWithoutChangingSignedBody(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	source := &sourceStub{directory: testDirectory(t, "storage")}
	config := tunnelConfig(source)
	config.Tunnels = tunnelFunc(func(context.Context, string) (string, error) { return listener.Addr().String(), nil })
	metadata := CallMetadata{SpaceID: "space-1", UserID: "user-1", TraceID: "trace-1"}
	startWireServer(t, listener, config.Credentials, "storage", metadata)
	c := newTestClient(t, config)
	body := []byte(" {\n\"data\": \"exact bytes\", \"number\": 1e+03 }\n")
	response, err := c.Forward(WithCallMetadata(context.Background(), metadata), secretService, "GetSecret", codec.SerializationTypeJSON, body)
	require.NoError(t, err)
	require.Equal(t, body, response)
}

func TestRealTRPCObjectAndRawJSONRoundTrip(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	source := &sourceStub{directory: testDirectory(t, "storage")}
	config := tunnelConfig(source)
	config.Tunnels = tunnelFunc(func(context.Context, string) (string, error) { return listener.Addr().String(), nil })
	startWireServer(t, listener, config.Credentials, "storage")
	c := newTestClient(t, config)
	rsp := &wrapperspb.StringValue{}
	require.NoError(t, c.Invoke(context.Background(), secretService, "GetSecret", wrapperspb.String("signed object"), rsp))
	require.Equal(t, "signed object", rsp.Value)
	body := []byte(" { \"Data\": \"keep bytes\", \"n\": 1 }\n")
	raw, err := c.Forward(context.Background(), secretService, "GetSecret", codec.SerializationTypeJSON, body)
	require.NoError(t, err)
	require.Equal(t, body, raw)
	// Duplicate protobuf fields are valid but would change if decoded and
	// re-encoded by a forwarding layer.
	body = []byte{0x0a, 0x01, 'a', 0x0a, 0x01, 'b'}
	raw, err = c.Forward(context.Background(), secretService, "GetSecret", codec.SerializationTypePB, body)
	require.NoError(t, err)
	require.Equal(t, body, raw)
}

type countingListener struct {
	net.Listener
	accepted atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

func TestRealTRPCTLSRejectsWrongCAAndHostAfterSuccessfulCall(t *testing.T) {
	ca, cert, key := testCertificates(t)
	pair, err := tls.LoadX509KeyPair(cert, key)
	require.NoError(t, err)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12})
	require.NoError(t, err)
	creds := authtest.Identity("moox-cli")
	counted := &countingListener{Listener: listener}
	startWireServer(t, counted, creds, "storage")
	body := []byte(`{"id":1}`)
	headers, err := gatewayauth.Sign(creds, gatewayauth.Request{TargetNode: "storage", Callee: secretService, Func: "GetSecret", Body: body}, time.Now())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ep := endpoint{address: listener.Addr().String(), target: "storage", caFile: ca, serverName: "storage"}
	pool := newRPCPool()
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	rsp, err := pool.invoke(ctx, ep, secretService, "GetSecret", codec.SerializationTypeJSON, body, headers)
	require.NoError(t, err)
	require.Equal(t, body, rsp)
	headers, err = gatewayauth.Sign(creds, gatewayauth.Request{TargetNode: "storage", Callee: secretService, Func: "GetSecret", Body: body}, time.Now())
	require.NoError(t, err)
	_, err = pool.invoke(ctx, ep, secretService, "GetSecret", codec.SerializationTypeJSON, body, headers)
	require.NoError(t, err)
	require.EqualValues(t, 1, counted.accepted.Load(), "same TLS identity reuses its connection")
	ep.serverName = "wrong-host"
	_, err = pool.invoke(ctx, ep, secretService, "GetSecret", codec.SerializationTypeJSON, body, headers)
	require.Error(t, err)
	ep.serverName = "storage"
	ep.caFile, _, _ = testCertificates(t)
	_, err = pool.invoke(ctx, ep, secretService, "GetSecret", codec.SerializationTypeJSON, body, headers)
	require.Error(t, err)
	require.NoError(t, pool.Close())
	pool.mu.Lock()
	remaining := len(pool.conns)
	pool.mu.Unlock()
	require.Zero(t, remaining)
	_, err = pool.Get("tcp", ep.address, connpool.NewGetOptions())
	require.ErrorIs(t, err, net.ErrClosed)
}

// byteCountingConn 统计经过连接的字节数，用于确认压缩确实缩小了线上流量。
// 读方向在 Read 返回后累加即可：服务端要读完、验完请求才会回写响应，客户端收到响应时请求字节已计入。
type byteCountingConn struct {
	net.Conn
	read, written *atomic.Int64
}

func (c *byteCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// Write 先计数再写：客户端可能在本函数返回前就收完响应并读取计数，写后再累加会偶发读到 0。
func (c *byteCountingConn) Write(p []byte) (int, error) {
	c.written.Add(int64(len(p)))
	return c.Conn.Write(p)
}

type byteCountingListener struct {
	net.Listener
	read, written atomic.Int64
}

func (l *byteCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &byteCountingConn{Conn: conn, read: &l.read, written: &l.written}, nil
}

func TestRealTRPCZstdCompressionKeepsSignedBodyAndShrinksWire(t *testing.T) {
	body := []byte(`{"rows":"` + strings.Repeat("kline-row-0123456789,", 4000) + `"}`)
	run := func(compress bool) (read, written int64) {
		base, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listener := &byteCountingListener{Listener: base}
		creds := authtest.Identity("moox-cli")
		startWireServer(t, listener, creds, "storage")
		headers, err := gatewayauth.Sign(creds, gatewayauth.Request{TargetNode: "storage", Callee: secretService, Func: "GetSecret", Body: body}, time.Now())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pool := newRPCPool()
		defer pool.Close()
		rsp, err := pool.invoke(ctx, endpoint{address: base.Addr().String(), target: "storage", compress: compress}, secretService, "GetSecret", codec.SerializationTypeJSON, body, headers)
		require.NoError(t, err)
		require.Equal(t, body, rsp, "服务端看到并回显的必须是未压缩的原始请求体，签名才能通过")
		return listener.read.Load(), listener.written.Load()
	}
	plainRead, plainWritten := run(false)
	zstdRead, zstdWritten := run(true)
	require.Less(t, zstdRead*5, plainRead, "请求方向应显著缩小")
	require.Less(t, zstdWritten*5, plainWritten, "响应方向应随请求压缩类型一并压缩")
}

// 真实 tRPC 链路上的本机直连：先按服务目录校验放行名单（未放行的方法在客户端即被拒绝），
// 已放行的方法原样到达本机服务，线上没有任何签名头、不压缩，只带调用元数据。
func TestRealTRPCLocalDirectCallCarriesNoSignature(t *testing.T) {
	const sysDeployService = "trpc.moox.ops.SysDeploy"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	type received struct {
		rpc      string
		headers  http.Header
		compress int
	}
	var mu sync.Mutex
	var calls []received
	svc := server.New(server.WithTransport(transport.NewServerTransport()), server.WithListener(listener), server.WithAddress(listener.Addr().String()), server.WithNetwork("tcp"), server.WithProtocol("trpc"), server.WithCurrentSerializationType(codec.SerializationTypeNoop), server.WithServiceName(sysDeployService))
	desc := &server.ServiceDesc{ServiceName: sysDeployService, HandlerType: ((*interface{})(nil)), Methods: []server.Method{{Name: "*", Func: func(_ interface{}, ctx context.Context, f server.FilterFunc) (interface{}, error) {
		request := &codec.Body{}
		filters, err := f(request)
		if err != nil {
			return nil, err
		}
		return filters.Filter(ctx, request, func(ctx context.Context, input interface{}) (interface{}, error) {
			message := codec.Message(ctx)
			headers := http.Header{}
			for key, value := range message.ServerMetaData() {
				headers.Set(key, string(value))
			}
			mu.Lock()
			calls = append(calls, received{rpc: message.ServerRPCName(), headers: headers, compress: message.CompressType()})
			mu.Unlock()
			return &codec.Body{Data: input.(*codec.Body).Data}, nil
		})
	}}}}
	require.NoError(t, svc.Register(desc, struct{}{}))
	go func() { _ = svc.Serve() }()
	t.Cleanup(func() { _ = svc.Close(nil) })

	var ports []int
	t.Cleanup(SetLocalServiceAddressForTest(func(port int) string {
		ports = append(ports, port)
		return listener.Addr().String()
	}))
	c := newTestClient(t, internalConfig(t, &sourceStub{directory: testDirectory(t, "storage")}, "storage"))
	require.False(t, c.catalog.Allowed("monitor", secretService, "UpdateSecret"))
	require.False(t, c.catalog.Allowed("monitor", sysDeployService, "SyncTopology"))
	require.True(t, c.catalog.Allowed("monitor", sysDeployService, "GetCatalog"))

	body := []byte(`{"rows":"` + strings.Repeat("kline-row-0123456789,", 400) + `"}`)
	ctx := WithCallMetadata(context.Background(), CallMetadata{SpaceID: "space-1", UserID: "user-1", TraceID: "trace-1"})

	// 未放行调用即便同机也不得直连发送。
	_, err = c.Forward(ctx, secretService, "UpdateSecret", codec.SerializationTypeJSON, body)
	require.ErrorContains(t, err, "not allowed")
	_, err = c.Forward(ctx, sysDeployService, "SyncTopology", codec.SerializationTypeJSON, body)
	require.ErrorContains(t, err, "not allowed")
	require.Empty(t, ports, "被拒绝的同机调用不得拨号")

	// 已放行调用直连本机回环端口，不签名、不压缩，透传调用元数据。
	response, err := c.Forward(ctx, sysDeployService, "GetCatalog", codec.SerializationTypeJSON, body)
	require.NoError(t, err)
	require.Equal(t, body, response)
	require.Equal(t, []int{11109}, ports, "按服务目录里的服务端口取直连地址")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, calls, 1)
	require.Equal(t, "/"+sysDeployService+"/GetCatalog", calls[0].rpc)
	require.Empty(t, signatureHeaders(calls[0].headers), "本机直连的线上请求不带签名头")
	require.Equal(t, "space-1", calls[0].headers.Get("X-Space-Id"))
	require.Equal(t, "user-1", calls[0].headers.Get("X-User-Id"))
	require.Equal(t, "trace-1", calls[0].headers.Get("X-Trace-Id"))
	require.Equal(t, codec.CompressTypeNoop, calls[0].compress, "本机直连不压缩")
}
