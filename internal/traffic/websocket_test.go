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

	"ccLoad/internal/model"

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
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	req.SetModel("m")
	metered.SetAttempt(req.Attempt(1, "alpha", "m"))

	for _, size := range []int{0, 1, 125, 126, 65535, 65536} {
		sent := bytes.Repeat([]byte{0x8a}, size)
		if err := conn.WriteMessage(websocket.BinaryMessage, sent); err != nil {
			t.Fatalf("write %d: %v", size, err)
		}
		if got := readMessage(t, conn); !bytes.Equal(got, sent) {
			t.Fatalf("size %d: received %d different bytes", size, len(got))
		}
		want := model.TrafficBytes{UpstreamIn: int64(size), UpstreamOut: int64(size)}
		if got := sumOf(rec.Take(), anyDims); got != want {
			t.Fatalf("size %d: bytes = %+v, want %+v", size, got, want)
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
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	req.SetModel("m")
	turn := func(channelID int64, size int) {
		t.Helper()
		metered.SetAttempt(req.Attempt(channelID, "", "m"))
		if err := conn.WriteMessage(websocket.TextMessage, make([]byte, size)); err != nil {
			t.Fatalf("write: %v", err)
		}
		readMessage(t, conn)
	}

	readMessage(t, conn) // 首回合之前
	turn(1, 7)
	readMessage(t, conn) // 回合结束之后
	turn(2, 9)

	batch := rec.Take()
	for channelID, want := range map[int64]model.TrafficBytes{
		1: {UpstreamIn: 5 + 100 + 20, UpstreamOut: 7},
		2: {UpstreamIn: 3000, UpstreamOut: 9},
	} {
		if got := sumOf(batch, func(d model.TrafficDims) bool { return d.ChannelID == channelID }); got != want {
			t.Fatalf("channel %d bytes = %+v, want %+v", channelID, got, want)
		}
	}
}
