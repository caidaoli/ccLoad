package traffic

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

/**
 * @brief 每次只读出几个字节的连接，使帧头与载荷跨多次读取。
 */
type trickleConn struct {
	net.Conn
}

/**
 * @brief 最多读取三个字节。
 * @param p 目标缓冲区。
 * @return 读取的字节数。
 * @return 底层连接的读取错误。
 */
func (c trickleConn) Read(p []byte) (int, error) {
	return c.Conn.Read(p[:min(len(p), 3)])
}

/**
 * @brief 启动 WebSocket 服务端并用计量连接接入。
 * @param t 测试上下文。
 * @param serve 服务端对已升级连接的处理。
 * @return 客户端连接。
 * @return 客户端底层的计量连接。
 */
func dialMetered(t *testing.T, serve func(*websocket.Conn)) (*websocket.Conn, *WebsocketConn) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		serve(conn)
	}))
	t.Cleanup(server.Close)
	var metered *WebsocketConn
	dialer := &websocket.Dialer{NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		metered = NewWebsocketConn(trickleConn{Conn: conn})
		return metered, nil
	}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	return conn, metered
}

/**
 * @brief 读取一条消息。
 * @param t 测试上下文。
 * @param conn 读取的连接。
 * @return 消息内容。
 */
func readMessage(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	_, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return message
}

/**
 * @brief 验证各种长度编码、分片与穿插控制帧下，两个方向都只计数据帧载荷。
 * @param t 测试上下文。
 */
func TestWebsocketConnCountsDataPayloadOnly(t *testing.T) {
	conn, metered := dialMetered(t, func(conn *websocket.Conn) {
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			// 每次 Write 超过缓冲区都会单独成为一个分片，分片之间插入 ping。
			w, err := conn.NextWriter(kind)
			if err != nil {
				t.Errorf("next writer: %v", err)
				return
			}
			half := len(message) / 2
			_, _ = w.Write(message[:half])
			_ = conn.WriteControl(websocket.PingMessage, []byte("ping payload"), time.Now().Add(time.Second))
			_, _ = w.Write(message[half:])
			if err := w.Close(); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
	})

	for _, size := range []int{0, 1, 125, 126, 65535, 65536} {
		req := &Request{}
		metered.SetAttempt(req.Attempt())
		sent := bytes.Repeat([]byte{0x8a}, size)
		if err := conn.WriteMessage(websocket.BinaryMessage, sent); err != nil {
			t.Fatalf("write %d: %v", size, err)
		}
		if got := readMessage(t, conn); !bytes.Equal(got, sent) {
			t.Fatalf("size %d: received %d different bytes", size, len(got))
		}
		if entry := finish(req); *entry.TrafficIn != int64(size) || *entry.TrafficOut != int64(size) {
			t.Fatalf("size %d: upstream in = %d, out = %d", size, *entry.TrafficIn, *entry.TrafficOut)
		}
	}
}

/**
 * @brief 验证复用连接按帧到达时的占用者归属，回合外的帧归最近回合，首回合之前的帧归首回合。
 * @param t 测试上下文。
 */
func TestWebsocketConnAttributesFramesToOccupant(t *testing.T) {
	conn, metered := dialMetered(t, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.TextMessage, make([]byte, 5))
		for _, replies := range [][]int{{100, 20}, {3000}} {
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Errorf("read: %v", err)
				return
			}
			for _, size := range replies {
				_ = conn.WriteMessage(websocket.TextMessage, make([]byte, size))
			}
		}
		_, _, _ = conn.ReadMessage()
	})
	turn := func(req *Request, size int) {
		t.Helper()
		metered.SetAttempt(req.Attempt())
		if err := conn.WriteMessage(websocket.TextMessage, make([]byte, size)); err != nil {
			t.Fatalf("write: %v", err)
		}
		readMessage(t, conn)
	}

	first, second := &Request{}, &Request{}
	readMessage(t, conn) // 首回合之前
	turn(first, 7)
	readMessage(t, conn) // 回合结束之后
	turn(second, 9)

	for _, tc := range []struct {
		name    string
		req     *Request
		in, out int64
	}{
		{name: "first", req: first, in: 5 + 100 + 20, out: 7},
		{name: "second", req: second, in: 3000, out: 9},
	} {
		if entry := finish(tc.req); *entry.TrafficIn != tc.in || *entry.TrafficOut != tc.out {
			t.Fatalf("%s turn upstream in = %d, out = %d, want %d and %d", tc.name, *entry.TrafficIn, *entry.TrafficOut, tc.in, tc.out)
		}
	}
}
