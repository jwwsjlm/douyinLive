package douyinLive

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"sync"

	"github.com/jwwsjlm/douyinlive-proto/generated/new_douyin"
	"google.golang.org/protobuf/proto"
)

const pushInternalExtHeader = "im-internal_ext"

type gzipFrameReader struct {
	source bytes.Reader
	gzip.Reader
}

var gzipFrameReaders = sync.Pool{New: func() any { return new(gzipFrameReader) }}

func pushHeaderValue(headers []*new_douyin.Webcast_Im_PushHeader, key string) string {
	for _, header := range headers {
		if header.Key == key {
			return header.Value
		}
	}
	return ""
}

// handleGzipMessage 解压并解析 gzip 编码的 PushFrame 载荷。
// handleGzipMessage decompresses and decodes a gzip-encoded PushFrame payload.
// 参数/Parameters:
//   - pushFrame: 上游 WebSocket PushFrame。 Upstream WebSocket PushFrame.
//   - response: 复用的响应对象。 Reused response object.
//   - controlMsg: 复用的控制消息对象。 Reused control-message object.
func (dl *DouyinLive) handleGzipMessage(pushFrame *new_douyin.Webcast_Im_PushFrame, response *new_douyin.Webcast_Im_Response, controlMsg *new_douyin.Webcast_Im_ControlMessage) {
	if err := dl.decodeGzipResponse(pushFrame.Payload, pushFrame, response, controlMsg); err != nil {
		dl.logger.Warn("解析 GZIP Response 失败", "live_id", dl.liveID, "payload_len", len(pushFrame.Payload), "err", err)
	}
}

// handlePlainMessage 解析未压缩的 PushFrame 载荷。
// handlePlainMessage decodes an uncompressed PushFrame payload.
// 参数/Parameters:
//   - pushFrame: 上游 WebSocket PushFrame。 Upstream WebSocket PushFrame.
//   - response: 复用的响应对象。 Reused response object.
//   - controlMsg: 复用的控制消息对象。 Reused control-message object.
func (dl *DouyinLive) handlePlainMessage(pushFrame *new_douyin.Webcast_Im_PushFrame, response *new_douyin.Webcast_Im_Response, controlMsg *new_douyin.Webcast_Im_ControlMessage) {
	if err := dl.decodeResponse(pushFrame.Payload, pushFrame, response, controlMsg); err != nil {
		dl.logger.Warn("解析 Response 失败", "live_id", dl.liveID, "payload_len", len(pushFrame.Payload), "err", err)
	}
}

// decodeResponse 反序列化响应、按需 ACK，并分发其中的业务消息。
// decodeResponse unmarshals a response, sends ACK when needed, and dispatches contained messages.
// 参数/Parameters:
//   - data: 待解析的响应 protobuf 字节。 Response protobuf bytes to decode.
//   - pushFrame: 当前 PushFrame，用于 ACK 和日志上下文。 Current PushFrame for ACK and logging context.
//   - response: 复用的响应对象。 Reused response object.
//   - controlMsg: 复用的控制消息对象。 Reused control-message object.
func (dl *DouyinLive) decodeResponse(data []byte, pushFrame *new_douyin.Webcast_Im_PushFrame, response *new_douyin.Webcast_Im_Response, controlMsg *new_douyin.Webcast_Im_ControlMessage) error {
	*response = new_douyin.Webcast_Im_Response{}
	if err := proto.Unmarshal(data, response); err != nil {
		return err
	}

	dl.applyWebsocketResponseState(response)

	// 客户端 ACK 回显的是下行 PushFrame 头部 im-internal_ext 的原值，而不是
	// Response 内部的 internal_ext 字段；抓包实测两者 first_req_ms/seq 存在系统性差异。
	// The client ACK echoes the raw im-internal_ext PushFrame header, not the
	// Response.internal_ext field; captures show they systematically differ.
	ackExt := pushHeaderValue(pushFrame.Headers, pushInternalExtHeader)
	if ackExt == "" && response.NeedAck {
		ackExt = response.InternalExt
	}
	if ackExt != "" {
		dl.sendAck(pushFrame.LogID, ackExt)
	}

	for _, msg := range response.Messages {
		if dl.isManualClose() || !dl.isLiveStatus() {
			break
		}
		dl.handleSingleMessage(msg, controlMsg)
	}
	return nil
}

// decodeGzipResponse 解压 gzip 响应并复用普通响应解析流程。
// decodeGzipResponse decompresses a gzip response and reuses the normal response decoder.
// 参数/Parameters:
//   - data: gzip 压缩的响应 protobuf 字节。 Gzip-compressed response protobuf bytes.
//   - pushFrame: 当前 PushFrame，用于 ACK 和日志上下文。 Current PushFrame for ACK and logging context.
//   - response: 复用的响应对象。 Reused response object.
//   - controlMsg: 复用的控制消息对象。 Reused control-message object.
func (dl *DouyinLive) decodeGzipResponse(data []byte, pushFrame *new_douyin.Webcast_Im_PushFrame, response *new_douyin.Webcast_Im_Response, controlMsg *new_douyin.Webcast_Im_ControlMessage) error {
	buf := dl.bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() > maxGzipPayloadSize {
			return
		}
		buf.Reset()
		dl.bufferPool.Put(buf)
	}()

	gz := gzipFrameReaders.Get().(*gzipFrameReader)
	gz.source.Reset(data)
	defer func() {
		// Release the previous frame and its optional header data before pooling.
		gz.source.Reset(nil)
		gz.Header = gzip.Header{}
		gzipFrameReaders.Put(gz)
	}()
	if err := gz.Reset(&gz.source); err != nil {
		return err
	}
	defer gz.Close()

	if _, err := buf.ReadFrom(io.LimitReader(gz, maxGzipPayloadSize+1)); err != nil {
		return err
	}
	if buf.Len() > maxGzipPayloadSize {
		return fmt.Errorf("gzip payload too large: %d bytes", buf.Len())
	}

	return dl.decodeResponse(buf.Bytes(), pushFrame, response, controlMsg)
}

// handleSingleMessage 处理单条业务消息，并识别下播控制消息。
// handleSingleMessage handles one business message and detects live-end control messages.
func (dl *DouyinLive) handleSingleMessage(msg *new_douyin.Webcast_Im_Message,
	controlMsg *new_douyin.Webcast_Im_ControlMessage) {
	if dl.isManualClose() || !dl.isLiveStatus() {
		return
	}

	if msg.Method == "WebcastControlMessage" {
		if err := proto.Unmarshal(msg.Payload, controlMsg); err != nil {
			dl.logger.Warn("解析控制消息失败", "live_id", dl.liveID, "payload_len", len(msg.Payload), "err", err)
			return
		}
		dl.emitEvent(msg, controlMsg)
		if controlMsg.GetAction() == controlActionLiveEnd {
			dl.logger.Info("收到直播结束控制消息", "live_id", dl.liveID, "live_name", dl.GetName(), "title", dl.GetTitle(), "action", controlMsg.GetAction())
			dl.setLiveStatus(false)
		}
		return
	}

	dl.emitEvent(msg, nil)
}
