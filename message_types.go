package douyinLive

const (
	// WebcastChatMessage 表示聊天消息类型。
	// WebcastChatMessage identifies chat messages.
	WebcastChatMessage = "WebcastChatMessage"
	// WebcastGiftMessage 表示礼物消息类型。
	// WebcastGiftMessage identifies gift messages.
	WebcastGiftMessage = "WebcastGiftMessage"
	// WebcastLikeMessage 表示点赞消息类型。
	// WebcastLikeMessage identifies like messages.
	WebcastLikeMessage = "WebcastLikeMessage"
	// WebcastMemberMessage 表示成员进入或成员事件消息类型。
	// WebcastMemberMessage identifies member-enter or member event messages.
	WebcastMemberMessage = "WebcastMemberMessage"
	// WebcastSocialMessage 表示关注、分享等社交消息类型。
	// WebcastSocialMessage identifies social messages such as follow or share events.
	WebcastSocialMessage = "WebcastSocialMessage"
	// WebcastRoomUserSeqMessage 表示直播间在线人数序列消息类型。
	// WebcastRoomUserSeqMessage identifies room user sequence messages.
	WebcastRoomUserSeqMessage = "WebcastRoomUserSeqMessage"
	// WebcastFansclubMessage 表示粉丝团消息类型。
	// WebcastFansclubMessage identifies fans club messages.
	WebcastFansclubMessage = "WebcastFansclubMessage"
	// WebcastControlMessage 表示直播控制消息类型。
	// WebcastControlMessage identifies live control messages.
	WebcastControlMessage = "WebcastControlMessage"
	// WebcastEmojiChatMessage 表示表情聊天消息类型。
	// WebcastEmojiChatMessage identifies emoji chat messages.
	WebcastEmojiChatMessage = "WebcastEmojiChatMessage"
	// WebcastRoomStatsMessage 表示直播间统计消息类型。
	// WebcastRoomStatsMessage identifies room statistics messages.
	WebcastRoomStatsMessage = "WebcastRoomStatsMessage"
	// WebcastRoomMessage 表示直播间系统消息类型。
	// WebcastRoomMessage identifies room system messages.
	WebcastRoomMessage = "WebcastRoomMessage"
	// WebcastRoomRankMessage 表示直播间排行消息类型。
	// WebcastRoomRankMessage identifies room ranking messages.
	WebcastRoomRankMessage = "WebcastRoomRankMessage"
	// WebcastBattleStatusMessage 表示直播 PK 状态消息。
	// WebcastBattleStatusMessage identifies live battle status messages.
	WebcastBattleStatusMessage = "WebcastBattleStatusMessage"
)

// 核心运行时类型定义在 douyin.go 和 live_message.go。
// Core runtime types are defined in douyin.go and live_message.go.
