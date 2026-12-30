package traffic

import (
	"encoding/binary"
	"net"
	"sync/atomic"
)

/**
 * @brief 按帧计量 WebSocket 客户端连接的明文读写。
 * @details 只计数据帧载荷，握手、帧头、掩码与控制帧不计；启用 permessage-deflate 时载荷是压缩后的大小。
 */
type WebsocketConn struct {
	net.Conn                          ///< 被计量的明文连接。
	attempt   atomic.Pointer[Attempt] ///< 占用连接的尝试；回合结束后保留，回合外的帧归最近回合。
	in        websocketFrames         ///< 读方向的帧状态，只由读取方使用。
	out       websocketFrames         ///< 写方向的帧状态，只由写入方使用。
	unclaimed int                     ///< 首个回合占用连接前收到的载荷，只由读取方使用。
}

/**
 * @brief 包装尚未发送握手请求的明文连接。
 * @param conn TCP 连接，或已完成握手的 TLS 连接。
 * @return 计量连接，首次 SetAttempt 之前不记账。
 */
func NewWebsocketConn(conn net.Conn) *WebsocketConn {
	return &WebsocketConn{Conn: conn}
}

/**
 * @brief 让后续到达和发出的数据帧归属指定尝试。
 * @param attempt 占用连接的尝试，nil 表示不计量。
 * @note 并发安全；应在写出该回合的首帧之前调用。
 */
func (c *WebsocketConn) SetAttempt(attempt *Attempt) {
	c.attempt.Store(attempt)
}

/**
 * @brief 读取数据并计量收到的载荷。
 * @param p 目标缓冲区。
 * @return 读取的字节数。
 * @return 底层连接的读取错误。
 */
func (c *WebsocketConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.unclaimed += c.in.payload(p[:n])
	if attempt := c.attempt.Load(); attempt != nil {
		attempt.AddUpstreamIn(c.unclaimed)
		c.unclaimed = 0
	}
	return n, err
}

/**
 * @brief 写出数据并计量实际发出的载荷。
 * @param p 待写出的数据。
 * @return 写出的字节数。
 * @return 底层连接的写出错误。
 */
func (c *WebsocketConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	sent := c.out.payload(p[:n])
	if attempt := c.attempt.Load(); attempt != nil {
		attempt.AddUpstreamOut(sent)
	}
	return n, err
}

/**
 * @brief 单个方向上跨多次读写的解析状态。
 */
type websocketFrames struct {
	upgraded  bool   ///< HTTP 握手头是否已结束。
	emptyLine bool   ///< 握手头的当前行是否为空。
	header    []byte ///< 尚未收齐的帧头。
	remaining uint64 ///< 当前帧尚未经过的载荷字节数。
	data      bool   ///< 当前帧是否为数据帧。
}

/**
 * @brief 推进解析状态并统计数据帧载荷。
 * @param p 该方向上按序经过的下一段字节。
 * @return p 中属于数据帧载荷的字节数。
 */
func (f *websocketFrames) payload(p []byte) int {
	for ; len(p) > 0 && !f.upgraded; p = p[1:] {
		switch p[0] {
		case '\n':
			f.upgraded = f.emptyLine
			f.emptyLine = true
		case '\r':
		default:
			f.emptyLine = false
		}
	}
	total := 0
	for len(p) > 0 {
		if f.remaining > 0 {
			n := min(f.remaining, uint64(len(p)))
			f.remaining -= n
			if f.data {
				total += int(n)
			}
			p = p[n:]
			continue
		}
		f.header = append(f.header, p[0])
		p = p[1:]
		f.beginFrame()
	}
	return total
}

/**
 * @brief 帧头收齐后开始统计该帧的载荷（RFC 6455 第 5.2 节）。
 */
func (f *websocketFrames) beginFrame() {
	if len(f.header) < 2 {
		return
	}
	extended := 0
	length := uint64(f.header[1] & 0x7f)
	switch length {
	case 126:
		extended = 2
	case 127:
		extended = 8
	}
	size := 2 + extended
	if f.header[1]&0x80 != 0 {
		size += 4 // 掩码
	}
	if len(f.header) < size {
		return
	}
	switch extended {
	case 2:
		length = uint64(binary.BigEndian.Uint16(f.header[2:]))
	case 8:
		length = binary.BigEndian.Uint64(f.header[2:])
	}
	f.data = f.header[0]&0x08 == 0
	f.remaining = length
	f.header = f.header[:0]
}
