package tdx

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestNormalClientSendsSetupThenRequestOverOneConnection(t *testing.T) {
	// 取证券数量的请求：普通行情里最短的一条，只用来验证三条 setup 之后在同一条连接上收发。
	request := []byte{0x0c, 0x0c, 0x18, 0x6c, 0x00, 0x01, 0x08, 0x00, 0x08, 0x00, 0x4e, 0x04, 0x00, 0x00, 0x75, 0xc7, 0x33, 0x01}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	serverErr := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		lengths := []int{len(setupCommands[0]), len(setupCommands[1]), len(setupCommands[2]), len(request)}
		for index, length := range lengths {
			request := make([]byte, length)
			if _, err := io.ReadFull(serverConn, request); err != nil {
				serverErr <- err
				return
			}
			body := []byte{0, 0}
			if index == len(lengths)-1 {
				body = []byte{42, 0}
			}
			frame := make([]byte, HeaderSize+len(body))
			binary.LittleEndian.PutUint16(frame[12:14], uint16(len(body)))
			binary.LittleEndian.PutUint16(frame[14:16], uint16(len(body)))
			if _, err := serverConn.Write(frame[:HeaderSize]); err != nil {
				serverErr <- err
				return
			}
			if _, err := serverConn.Write(body); err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()

	client, err := NewClient(ClientOptions{Host: "quotes.example", Port: 7709, Variant: ProtocolNormal, Timeout: time.Second, Dial: func(context.Context, string, string) (net.Conn, error) {
		return clientConn, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	body, _, err := client.Execute(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 2 || body[0] != 42 {
		t.Fatalf("响应 = %v，期望 [42 0]", body)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}
