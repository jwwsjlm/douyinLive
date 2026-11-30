package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/jwwsjlm/douyinLive/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const maxRetainedEventJSONCapacity = 64 << 10

var eventJSONBuffers = sync.Pool{New: func() any { return new([]byte) }}

type eventJSONMetadata struct {
	liveName, title, avatarThumb string
	fields                       []byte
}

// appendJSONStringField 向已有 JSON 对象字节流追加一个字符串字段。
// appendJSONStringField appends one string field to an existing JSON object buffer.
// 参数/Parameters:
//   - dst: 已有 JSON 对象字节流。 Existing JSON object bytes.
//   - key: 要追加的字段名。 Field name to append.
//   - value: 要追加的字段值。 Field value to append.
func appendJSONStringField(dst []byte, key, value string) []byte {
	if len(dst) == 0 || dst[len(dst)-1] != '{' {
		dst = append(dst, ',')
	}
	dst = append(dst, '"')
	dst = append(dst, key...)
	dst = append(dst, '"', ':')
	start := len(dst)
	dst = strconv.AppendQuote(dst, value)
	if !json.Valid(dst[start:]) {
		// Go quoting can emit escapes such as \x01 that JSON rejects.
		quoted, _ := json.Marshal(value)
		dst = append(dst[:start], quoted...)
	}
	return dst
}

// eventJSONFields returns the immutable JSON suffix for these room fields.
func (r *Room) eventJSONFields(liveName, title, avatarThumb string) []byte {
	if cached := r.eventJSONMetadata.Load(); cached != nil &&
		cached.liveName == liveName && cached.title == title && cached.avatarThumb == avatarThumb {
		return cached.fields
	}

	fields := appendJSONStringField(nil, "livename", liveName)
	fields = appendJSONStringField(fields, "title", title)
	fields = appendJSONStringField(fields, "avatarThumb", avatarThumb)
	if len(fields) <= maxRetainedEventJSONCapacity {
		r.eventJSONMetadata.Store(&eventJSONMetadata{liveName: liveName, title: title, avatarThumb: avatarThumb, fields: fields})
	}
	return fields
}

// buildEventJSON serializes a protobuf object and adds live room metadata.
func (r *Room) buildEventJSON(message proto.Message, method, liveName, title, avatarThumb string) ([]byte, error) {
	scratch := eventJSONBuffers.Get().(*[]byte)
	defer eventJSONBuffers.Put(scratch)
	result, err := (protojson.MarshalOptions{}).MarshalAppend((*scratch)[:0], message)
	if err != nil {
		return nil, err
	}
	if len(result) < 2 || result[0] != '{' || result[len(result)-1] != '}' {
		return nil, errors.New("无效的事件 JSON")
	}
	result = result[:len(result)-1]
	result = appendJSONStringField(result, "method", method)
	result = append(result, r.eventJSONFields(liveName, title, avatarThumb)...)
	result = append(result, '}')
	if cap(result) <= maxRetainedEventJSONCapacity {
		*scratch = result[:0]
	}
	// Downstream queues can retain the message after the scratch buffer is reused.
	return bytes.Clone(result), nil
}

func (r *Room) updateMetadataFromDouyinLive(d *douyinLive.DouyinLive) {
	if d == nil {
		return
	}
	liveName := d.GetName()
	title := d.GetTitle()
	avatarThumb := d.GetAvatarThumb()
	userUniqueID := d.GetUserUniqueID()
	accountOnly := d.HasAnchorOnlyPageIdentity()

	r.mu.Lock()
	r.applyMetadataLocked(userUniqueID, liveName, title, avatarThumb, accountOnly)
	r.mu.Unlock()
}

// commitProbeMetadataForGeneration applies one probe result only while the
// probe instance and room-session generation are still current.
// commitProbeMetadataForGeneration 仅在探测实例及房间会话代次仍有效时提交元数据。
func (r *Room) commitProbeMetadataForGeneration(d *douyinLive.DouyinLive, sessionGeneration uint64, knownValid bool) bool {
	if d == nil {
		return false
	}
	userUniqueID := d.GetUserUniqueID()
	liveName := d.GetName()
	title := d.GetTitle()
	avatarThumb := d.GetAvatarThumb()
	accountOnly := d.HasAnchorOnlyPageIdentity()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.sessionGeneration != sessionGeneration || r.probeLive != d {
		return false
	}
	r.applyMetadataLocked(userUniqueID, liveName, title, avatarThumb, accountOnly)
	if knownValid {
		r.knownValid = true
	}
	return true
}

func (r *Room) applyMetadataLocked(userUniqueID, liveName, title, avatarThumb string, accountOnly bool) {
	if userUniqueID != "" {
		r.userUniqueID = userUniqueID
	}
	if liveName != "" {
		r.liveName = liveName
	}
	if title != "" {
		r.title = title
	}
	if avatarThumb != "" {
		r.avatarThumb = avatarThumb
	}
	if accountOnly {
		r.accountOnly = true
	} else {
		r.accountOnly = false
	}
}

func (r *Room) metadataSnapshot() (string, string, string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.liveName, r.title, r.avatarThumb, r.accountOnly
}

type systemStatusMessage struct {
	Type                 string `json:"type"`
	Event                string `json:"event"`
	Code                 string `json:"code"`
	Valid                *bool  `json:"valid"`
	Live                 *bool  `json:"live"`
	Status               string `json:"status"`
	StatusText           string `json:"status_text"`
	RoomID               string `json:"room_id"`
	LiveName             string `json:"live_name"`
	Title                string `json:"title"`
	AvatarThumb          string `json:"avatar_thumb"`
	HasRoom              *bool  `json:"has_room"`
	AccountOnly          *bool  `json:"account_only"`
	Message              string `json:"message"`
	Suggestion           string `json:"suggestion"`
	RetryIntervalSeconds *int   `json:"retry_interval_seconds,omitempty"`
	Ended                *bool  `json:"ended,omitempty"`
}

func marshalSystemStatusMessage(message systemStatusMessage) []byte {
	payload, err := json.Marshal(message)
	if err != nil {
		return []byte(`{"type":"system","event":"live_status","code":"SERIALIZATION_ERROR"}`)
	}
	return payload
}

func boolPtr(value bool) *bool { return &value }

// offlineStatusMessage 构造未开播状态通知。
// offlineStatusMessage builds the offline status notification.
func (r *Room) offlineStatusMessage() []byte {
	liveName, title, avatarThumb, accountOnly := r.metadataSnapshot()
	falseValue := false
	hasRoom := !accountOnly
	message := "直播间当前未开播，服务端会保持连接并继续轮询"
	code, status, statusText := "ROOM_OFFLINE", "offline", "直播间未开播"
	suggestion := "客户端不需要重连，保持当前 WebSocket 连接等待开播通知"
	if accountOnly {
		code, status, statusText = "ACCOUNT_OFFLINE_NO_ROOM", "account_offline", "账号存在但当前没有直播间"
		message = "账号存在，但网页没有返回直播间房间对象，可能是该账号从未开播或当前未创建直播间，当前按未开播处理"
		suggestion = "客户端不需要重连，保持当前 WebSocket 连接；如果该账号后续开播，服务端会自动切换为直播连接"
	}
	retrySeconds := int(r.notifyInterval / time.Second)
	return marshalSystemStatusMessage(systemStatusMessage{Type: "system", Event: "live_status", Code: code, Valid: boolPtr(true), Live: &falseValue, Status: status, StatusText: statusText, RoomID: r.id, LiveName: liveName, Title: title, AvatarThumb: avatarThumb, HasRoom: &hasRoom, AccountOnly: &accountOnly, Message: message, Suggestion: suggestion, RetryIntervalSeconds: &retrySeconds})
}

// statusUnknownMessage 构造暂时无法确认状态的通知，避免把风控验证页误报为房间不存在。
// statusUnknownMessage builds an indeterminate status notification instead of misclassifying a challenge page as a missing room.
func (r *Room) statusUnknownMessage() []byte {
	liveName, title, avatarThumb, accountOnly := r.metadataSnapshot()
	r.mu.Lock()
	knownValid := r.knownValid
	r.mu.Unlock()
	var hasRoom, accountOnlyValue *bool
	switch {
	case accountOnly:
		falseValue, trueValue := false, true
		hasRoom, accountOnlyValue = &falseValue, &trueValue
	case knownValid:
		trueValue, falseValue := true, false
		hasRoom, accountOnlyValue = &trueValue, &falseValue
	}
	return marshalSystemStatusMessage(systemStatusMessage{Type: "system", Event: "live_status", Code: "ROOM_STATUS_UNKNOWN", Valid: boolPtr(false), Live: nil, Status: "unknown", StatusText: "暂时无法确认直播状态", RoomID: r.id, LiveName: liveName, Title: title, AvatarThumb: avatarThumb, HasRoom: hasRoom, AccountOnly: accountOnlyValue, Message: "上游页面或接口暂时未返回可验证的房间状态，服务端会继续轮询", Suggestion: "客户端保持当前 WebSocket 连接，不要立即重连；若持续出现验证页或接口空响应，请配置有效登录 Cookie，或更换出口 IP/代理后重试", RetryIntervalSeconds: nil})
}

// offlineEndedStatusMessage 构造已下播状态通知。
// offlineEndedStatusMessage builds the ended-offline status notification.
func (r *Room) offlineEndedStatusMessage() []byte {
	liveName, title, avatarThumb, _ := r.metadataSnapshot()
	falseValue := false
	ended := true
	retrySeconds := int(r.notifyInterval / time.Second)
	return marshalSystemStatusMessage(systemStatusMessage{Type: "system", Event: "live_status", Code: "ROOM_ENDED", Valid: boolPtr(true), Live: &falseValue, Status: "ended", StatusText: "直播间已下播", RoomID: r.id, LiveName: liveName, Title: title, AvatarThumb: avatarThumb, Message: "直播间已经下播，服务端会保持连接并等待再次开播", Suggestion: "客户端不需要重连，保持当前 WebSocket 连接等待下一次开播", Ended: &ended, RetryIntervalSeconds: &retrySeconds})
}

// onlineStatusMessage 构造已开播状态通知。
// onlineStatusMessage builds the online status notification.
func (r *Room) onlineStatusMessage() []byte {
	liveName, title, avatarThumb, _ := r.metadataSnapshot()
	trueValue := true
	return marshalSystemStatusMessage(systemStatusMessage{Type: "system", Event: "live_status", Code: "ROOM_ONLINE", Valid: boolPtr(true), Live: &trueValue, Status: "online", StatusText: "直播间已开播", RoomID: r.id, LiveName: liveName, Title: title, AvatarThumb: avatarThumb, Message: "直播间已开播，后续将开始推送弹幕、礼物、点赞等直播消息", Suggestion: "客户端可以开始正常处理直播消息", RetryIntervalSeconds: nil})
}
