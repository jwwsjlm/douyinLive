package server

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/jwwsjlm/douyinLive/v2"
	"github.com/jwwsjlm/douyinlive-proto/generated/new_douyin"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestRoomForwardsBattleStatusMessage(t *testing.T) {
	room := &Room{logger: newAppLogger(nil)}
	client := NewClient("test", nil)
	room.handleDouyinEventForClients([]*Client{client}, &douyinLive.LiveMessage{
		Raw: &new_douyin.Webcast_Im_Message{
			Method: douyinLive.WebcastBattleStatusMessage,
			Payload: []byte{
				0x12, 0x01, 'a', // user_id_a
				0x1a, 0x01, 'b', // user_id_b
				0x20, 0x02, // status
				0x30, 0x3c, // total_duration
				0x38, 0x2a, // remaining_duration
			},
		},
	})
	select {
	case message := <-client.sendQueue:
		var got struct {
			Method, UserIDA, UserIDB, TotalDuration, RemainingDuration string
			Status                                                     int
		}
		if err := json.Unmarshal(message.payload, &got); err != nil {
			t.Fatal(err)
		}
		if got.Method != douyinLive.WebcastBattleStatusMessage || got.UserIDA != "a" || got.UserIDB != "b" ||
			got.Status != 2 || got.TotalDuration != "60" || got.RemainingDuration != "42" {
			t.Fatalf("unexpected battle status JSON: %+v", got)
		}
	default:
		t.Fatal("battle status message was not queued")
	}
}

func TestBuildEventJSONHandlesEmptyObject(t *testing.T) {
	var room Room
	got, err := room.buildEventJSON(&new_douyin.Webcast_Im_RoomMessage{}, "WebcastRoomMessage", "主播", "标题", "https://example.test/avatar")
	if err != nil {
		t.Fatalf("buildEventJSON() error = %v", err)
	}
	if !json.Valid(got) {
		t.Fatalf("buildEventJSON() returned invalid JSON: %s", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if payload["method"] != "WebcastRoomMessage" || payload["livename"] != "主播" || payload["title"] != "标题" {
		t.Fatalf("unexpected enriched payload: %#v", payload)
	}
}

func TestBuildEventJSONPreservesProtoJSON(t *testing.T) {
	var room Room
	msg := &new_douyin.Webcast_Im_ChatMessage{
		Common:    &new_douyin.Webcast_Im_Common{RoomId: 9007199254740993},
		Content:   "你说：\"你好\"",
		EventTime: 9007199254740995,
		ChatTags:  []int32{1, 2},
		ModelInfo: map[string]string{"language": "zh"},
	}
	got, err := room.buildEventJSON(msg, douyinLive.WebcastChatMessage, "", "换行\n控制符\a\v\x01", "https://example.test/?a=1&b=2")
	if err != nil {
		t.Fatalf("buildEventJSON() error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	want := map[string]any{
		"common":      map[string]any{"roomId": "9007199254740993"},
		"content":     msg.Content,
		"eventTime":   "9007199254740995",
		"chatTags":    []any{float64(1), float64(2)},
		"modelInfo":   map[string]any{"language": "zh"},
		"method":      douyinLive.WebcastChatMessage,
		"livename":    "",
		"title":       "换行\n控制符\a\v\x01",
		"avatarThumb": "https://example.test/?a=1&b=2",
	}
	if !reflect.DeepEqual(payload, want) {
		t.Fatalf("unexpected enriched payload: %#v", payload)
	}
}

func TestBuildEventJSONRejectsInvalidOrNonObjectJSON(t *testing.T) {
	var room Room
	for _, msg := range []proto.Message{
		wrapperspb.String("scalar"),
		&new_douyin.Webcast_Im_ChatMessage{Content: "\xff"},
	} {
		if _, err := room.buildEventJSON(msg, "method", "", "", ""); err == nil {
			t.Fatalf("buildEventJSON(%T) unexpectedly succeeded", msg)
		}
	}
}

func TestRoomKeepsQueuedJSONWhileReusingBuffer(t *testing.T) {
	room := &Room{logger: newAppLogger(nil)}
	clients := []*Client{NewClient("first", nil), NewClient("second", nil)}
	type payload struct{ Content, LiveName, Title, AvatarThumb string }
	wantMessages := []payload{
		{Content: "message one", LiveName: "first", Title: "带\"双引号\"的标题", AvatarThumb: "https://example.test/one"},
		{Content: "message two", Title: "换行\n和控制字符\x01", AvatarThumb: "https://example.test/two"},
		{Content: "message three", Title: "换行\n和控制字符\x01", AvatarThumb: "https://example.test/two"},
	}
	for _, want := range wantMessages {
		wire, err := proto.Marshal(&new_douyin.Webcast_Im_ChatMessage{Content: want.Content})
		if err != nil {
			t.Fatal(err)
		}
		room.handleDouyinEventForClients(clients, &douyinLive.LiveMessage{
			Raw:         &new_douyin.Webcast_Im_Message{Method: douyinLive.WebcastChatMessage, Payload: wire},
			LiveName:    want.LiveName,
			Title:       want.Title,
			AvatarThumb: want.AvatarThumb,
		})
	}
	for _, client := range clients {
		for _, want := range wantMessages {
			select {
			case message := <-client.sendQueue:
				var got payload
				if err := json.Unmarshal(message.payload, &got); err != nil || got != want {
					t.Fatalf("queued payload=%+v, want %+v, error=%v", got, want, err)
				}
			default:
				t.Fatalf("no queued message for %q", client.id)
			}
		}
	}
}
