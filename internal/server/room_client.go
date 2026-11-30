package server

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jwwsjlm/douyinLive/v2"
	"github.com/lxzan/gws"
)

// clientSendQueueSize 限制单个客户端的待发送消息队列长度。
// clientSendQueueSize limits the pending outbound queue size for each client.
const clientSendQueueSize = 256

// maxClientQueuedBytes bounds retained outbound payloads per downstream client.
// maxClientQueuedBytes 限制每个下游客户端待发送消息占用的总字节数。
const maxClientQueuedBytes = 16 << 20

// maxRoomPreparedFrameBytes budgets shared frame buffers per room.
const maxRoomPreparedFrameBytes = 1 << 20

// maxClientMessageBytes prevents one oversized upstream message from
// monopolizing memory for every connected downstream client.
// maxClientMessageBytes 防止单条异常上游消息占满所有下游客户端内存。
const maxClientMessageBytes = 8 << 20

// clientWriteTimeout 限制向客户端写消息的最长时间。
// clientWriteTimeout limits how long a write to a client may take.
const clientWriteTimeout = 5 * time.Second

// clientControlWriteTimeout bounds close and pong control-frame writes.
// clientControlWriteTimeout 限制 close 和 pong 控制帧的写入耗时。
const clientControlWriteTimeout = time.Second

// clientBatchCloseWaitTimeout is a single shared budget for a batch of client
// close handshakes. Each transport closes concurrently, so shutdown time does
// not grow linearly with the number of slow clients.
// clientBatchCloseWaitTimeout 是一批客户端关闭握手共享的总等待预算。
const clientBatchCloseWaitTimeout = clientControlWriteTimeout + 500*time.Millisecond

type enqueueResult uint8

const (
	enqueueAccepted enqueueResult = iota
	enqueueClientClosed
	enqueueQueueFull
	enqueueQueueBytesExceeded
	enqueueMessageTooLarge
)

// outboundMessage 表示写入客户端队列的一条待发送消息。
// outboundMessage represents one pending message in a client's outbound queue.
type outboundMessage struct {
	opcode   gws.Opcode
	payload  []byte
	prepared *preparedBroadcast
}

type preparedBroadcast struct {
	frame         *gws.Broadcaster
	remaining     atomic.Int64
	room          *Room
	reservedBytes int64
}

func (m outboundMessage) release() {
	if prepared := m.prepared; prepared != nil && prepared.remaining.Add(-1) == 0 {
		_ = prepared.frame.Close()
		prepared.room.preparedFrameBytes.Add(-prepared.reservedBytes)
	}
}

// clientCloseDirective describes the final application message and the short
// protocol close reason sent when a downstream client is disconnected.
// clientCloseDirective 描述断开下游客户端前发送的最终业务消息，以及符合协议长度限制的简短关闭原因。
type clientCloseDirective struct {
	message []byte
	code    uint16
	reason  string
}

var (
	errClientClosing           = errors.New("client connection is closing")
	normalClientClose          = clientCloseDirective{code: 1000, reason: "normal_close"}
	serviceClientClose         = clientCloseDirective{message: serviceClosingMessage, code: 1001, reason: "service_shutdown"}
	invalidRoomClientClose     = clientCloseDirective{message: roomInvalidMessage, code: 1008, reason: "room_not_found"}
	liveStartFailedClientClose = clientCloseDirective{message: liveStartFailedMessage, code: 1011, reason: "upstream_start_failed"}
	slowClientClose            = clientCloseDirective{message: slowClientClosingMessage, code: 1008, reason: "client_too_slow"}
)

// Client 表示一个下游 WebSocket 客户端连接。
// Client represents one downstream WebSocket client connection.
type Client struct {
	id              string
	conn            *gws.Conn
	compress        bool
	sendQueue       chan outboundMessage
	stopCh          chan struct{}
	closeDone       chan struct{}
	closeOnce       sync.Once
	stateMu         sync.RWMutex
	writeMu         sync.Mutex
	broadcastResult chan error // Reused under writeMu.
	queuedBytes     int
	// closeTransport is an optional test seam. Production clients use
	// closeNetworkTransport when it is nil.
	closeTransport func(*Client, clientCloseDirective)
}

// NewClient 创建客户端连接包装器。
// NewClient creates a client connection wrapper.
// 参数/Parameters:
//   - id: 客户端连接唯一 ID。 Unique client connection ID.
//   - conn: 底层 WebSocket 连接。 Underlying WebSocket connection.
func NewClient(id string, conn *gws.Conn) *Client {
	client := &Client{
		id:        id,
		conn:      conn,
		sendQueue: make(chan outboundMessage, clientSendQueueSize),
		stopCh:    make(chan struct{}),
		closeDone: make(chan struct{}),
	}
	if conn != nil && conn.Session() != nil {
		_, client.compress = conn.Session().Load(downstreamDeflateExtension)
	}
	return client
}

// enqueue 将消息放入客户端发送队列，队列满时返回 false。
// enqueue queues a message for the client and returns false when the queue is full.
// 参数/Parameters:
//   - opcode: 要发送的 WebSocket 帧类型。 WebSocket frame opcode to send.
//   - payload: 要发送的消息载荷。 Message payload to send.
func (c *Client) enqueue(opcode gws.Opcode, payload []byte) bool {
	return c.enqueueWithResult(opcode, payload) == enqueueAccepted
}

func (c *Client) enqueueWithResult(opcode gws.Opcode, payload []byte) enqueueResult {
	return c.enqueueMessage(outboundMessage{opcode: opcode, payload: payload})
}

func (c *Client) enqueueMessage(message outboundMessage) enqueueResult {
	size := len(message.payload)
	if size > maxClientMessageBytes {
		return enqueueMessageTooLarge
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	select {
	case <-c.stopCh:
		return enqueueClientClosed
	default:
	}
	if c.queuedBytes+size > maxClientQueuedBytes {
		return enqueueQueueBytesExceeded
	}

	select {
	case c.sendQueue <- message:
		c.queuedBytes += size
		return enqueueAccepted
	default:
		return enqueueQueueFull
	}
}

func (c *Client) releaseQueuedBytes(size int) {
	if size <= 0 {
		return
	}
	c.stateMu.Lock()
	c.queuedBytes -= size
	if c.queuedBytes < 0 {
		c.queuedBytes = 0
	}
	c.stateMu.Unlock()
}

// writeLoop 串行消费发送队列并写入客户端连接。
// writeLoop serially drains the outbound queue and writes to the client connection.
// 参数/Parameters:
//   - onWriteError: 写入失败时调用的清理回调。 Cleanup callback invoked on write failure.
func (c *Client) writeLoop(onWriteError func()) {
	for {
		select {
		case <-c.stopCh:
			return
		case msg, ok := <-c.sendQueue:
			if !ok {
				return
			}
			err := c.writeMessage(msg)
			msg.release()
			c.releaseQueuedBytes(len(msg.payload))
			if err != nil {
				c.close(normalClientClose)
				if onWriteError != nil {
					onWriteError()
				}
				return
			}
		}
	}
}

// beginClose idempotently stops the send loop and starts the bounded
// transport-close handshake. Batch owners can start every client first and
// then wait with one shared deadline.
// beginClose 幂等停止发送循环并启动有界的传输层关闭握手。
// 参数/Parameters:
//   - directive: 最终消息、关闭码和简短关闭原因。 Final message, close code, and short close reason.
func (c *Client) beginClose(directive clientCloseDirective) <-chan struct{} {
	if c == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	c.closeOnce.Do(func() {
		c.stateMu.Lock()
		close(c.stopCh)
		close(c.sendQueue)
		for message := range c.sendQueue {
			c.queuedBytes -= len(message.payload)
			message.release()
		}
		c.stateMu.Unlock()
		if c.conn == nil && c.closeTransport == nil {
			close(c.closeDone)
			return
		}
		go func() {
			defer close(c.closeDone)
			if c.closeTransport != nil {
				c.closeTransport(c, directive)
				return
			}
			closeNetworkTransport(c, directive)
		}()
	})
	return c.closeDone
}

// close preserves the synchronous single-client contract. Batch and slow-
// client paths use beginClose so all handshakes start before they wait.
// close 保留单客户端同步关闭语义；批量路径使用 beginClose 并发启动。
func (c *Client) close(directive clientCloseDirective) {
	<-c.beginClose(directive)
}

func closeNetworkTransport(c *Client, directive clientCloseDirective) {
	if c == nil || c.conn == nil {
		return
	}
	_ = c.writeFinalAndClose(directive)
	if nc := c.conn.NetConn(); nc != nil {
		_ = nc.Close()
	}
}

func (c *Client) writeFinalAndClose(directive clientCloseDirective) error {
	if c == nil || c.conn == nil {
		return errors.New("client connection is nil")
	}
	nc := c.conn.NetConn()
	if nc != nil {
		// Interrupt an already-blocked data write before waiting for writeMu.
		// 在等待 writeMu 前先打断可能阻塞的数据写入，避免关闭流程被慢客户端拖住。
		_ = nc.SetWriteDeadline(time.Now().Add(clientControlWriteTimeout))
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if nc != nil {
		_ = nc.SetWriteDeadline(time.Now().Add(clientControlWriteTimeout))
	}
	if len(directive.message) > 0 {
		if err := c.conn.WriteMessage(gws.OpcodeText, directive.message); err != nil {
			_ = c.conn.WriteClose(directive.code, []byte(directive.reason))
			return err
		}
	}
	return c.conn.WriteClose(directive.code, []byte(directive.reason))
}

func (c *Client) writeMessage(message outboundMessage) error {
	if c == nil || c.conn == nil {
		return errors.New("client connection is nil")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	nc := c.conn.NetConn()
	// Check the lifecycle state while holding stateMu before installing the
	// normal data-write deadline. Close() takes the same lock before applying
	// its shorter control-frame deadline, so a close that wins the race cannot
	// be overwritten with five seconds by a late queued write.
	// 在设置普通数据写 deadline 前持有 stateMu 检查生命周期，避免关闭流程
	// 已经先获胜时又被迟到的队列写覆盖为 5 秒 deadline。
	c.stateMu.RLock()
	select {
	case <-c.stopCh:
		c.stateMu.RUnlock()
		return errClientClosing
	default:
	}
	if nc != nil {
		_ = nc.SetWriteDeadline(time.Now().Add(clientWriteTimeout))
	}
	c.stateMu.RUnlock()
	if nc != nil {
		defer nc.SetWriteDeadline(time.Time{})
	}
	if message.prepared != nil {
		if c.broadcastResult == nil {
			c.broadcastResult = make(chan error, 1)
		}
		result := c.broadcastResult
		// Wait for the write before advancing the queue or clearing the deadline.
		if err := message.prepared.frame.Broadcast(c.conn, func(err error) { result <- err }); err == nil {
			return <-result
		}
	}
	return c.conn.WriteMessage(message.opcode, message.payload)
}

func (c *Client) writePong(payload []byte) error {
	if c == nil || c.conn == nil {
		return errors.New("client connection is nil")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	nc := c.conn.NetConn()
	c.stateMu.RLock()
	select {
	case <-c.stopCh:
		c.stateMu.RUnlock()
		return errClientClosing
	default:
	}
	if nc != nil {
		_ = nc.SetWriteDeadline(time.Now().Add(clientControlWriteTimeout))
	}
	c.stateMu.RUnlock()
	if nc != nil {
		defer nc.SetWriteDeadline(time.Time{})
	}
	return c.conn.WritePong(payload)
}

// closeClient 从房间移除并按指定关闭策略关闭客户端。
// closeClient removes a client from the room and closes it with the specified directive.
// 参数/Parameters:
//   - clientID: 要关闭的客户端 ID。 Client ID to close.
//   - directive: 最终业务消息和 WebSocket 关闭信息。 Final application message and WebSocket close information.
func (r *Room) closeClient(clientID string, directive clientCloseDirective) {
	client, _, removed := r.removeClient(clientID)
	if !removed {
		return
	}

	if client != nil {
		client.close(directive)
	}

	remaining := r.clientCount()
	r.logger.Info("客户端断开连接", "client_id", clientID, "room_id", r.id, "remaining_clients", remaining)

	if remaining == 0 {
		r.logger.Info("最后一个客户端已断开，正在关闭后台监听", "room_id", r.id)
		if !r.startTask(r.closeBackgroundWorkersIfIdle) {
			r.closeBackgroundWorkersIfIdle()
		}
	}
}

func (r *Room) clientIDForSocket(socket *gws.Conn) (string, bool) {
	if socket == nil {
		return "", false
	}
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()
	id, ok := r.connIDs[socket]
	return id, ok
}

// getClient 按 ID 获取客户端。
// getClient returns a client by ID.
// 参数/Parameters:
//   - clientID: 要查找的客户端 ID。 Client ID to look up.
func (r *Room) getClient(clientID string) (*Client, bool) {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()
	client, ok := r.clients[clientID]
	return client, ok
}

// removeClient 从房间移除客户端并返回剩余数量。
// removeClient removes a client from the room and returns the remaining count.
// 参数/Parameters:
//   - clientID: 要移除的客户端 ID。 Client ID to remove.
func (r *Room) removeClient(clientID string) (*Client, int, bool) {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	client, ok := r.clients[clientID]
	if !ok {
		return nil, len(r.clients), false
	}
	delete(r.clients, clientID)
	if client != nil && client.conn != nil {
		delete(r.connIDs, client.conn)
	}
	return client, len(r.clients), true
}

// removeClients removes a de-duplicated set of clients while holding the
// client-map lock only once. The caller must not hold r.mu while invoking this
// helper; callers may acquire r.mu after it returns, preserving the global
// lock order (mu -> clientsMu).
// removeClients 在一次 clientsMu 持有期间批量摘除去重后的客户端。
func (r *Room) removeClients(clientIDs []string) ([]*Client, int) {
	if r == nil {
		return nil, 0
	}
	if len(clientIDs) == 0 {
		return nil, r.clientCount()
	}
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()

	seen := make(map[string]struct{}, len(clientIDs))
	removed := make([]*Client, 0, len(clientIDs))
	for _, clientID := range clientIDs {
		if _, ok := seen[clientID]; ok {
			continue
		}
		seen[clientID] = struct{}{}
		client, ok := r.clients[clientID]
		if !ok {
			continue
		}
		delete(r.clients, clientID)
		if client != nil && client.conn != nil {
			delete(r.connIDs, client.conn)
		}
		removed = append(removed, client)
	}
	return removed, len(r.clients)
}

// clientCount 返回当前客户端数量。
// clientCount returns the current number of clients.
func (r *Room) clientCount() int {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()
	return len(r.clients)
}

// snapshotClients 获取客户端快照，避免广播时长时间持锁。
// snapshotClients takes a client snapshot to avoid holding locks while broadcasting.
func (r *Room) snapshotClients() []*Client {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()
	clients := make([]*Client, 0, len(r.clients))
	for _, client := range r.clients {
		clients = append(clients, client)
	}
	return clients
}

// clearClients 清空客户端表并返回被移除的客户端。
// clearClients clears the client map and returns the removed clients.
func (r *Room) clearClients() []*Client {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	clients := make([]*Client, 0, len(r.clients))
	for _, client := range r.clients {
		clients = append(clients, client)
	}
	r.clients = make(map[string]*Client)
	r.connIDs = make(map[*gws.Conn]string)
	return clients
}

// AddClient 将新的下游 WebSocket 客户端接入房间，并按房间状态启动监听或返回状态。
// AddClient attaches a downstream WebSocket client and starts listening or returns status based on room state.
// 参数/Parameters:
//   - socket: 下游客户端 WebSocket 连接。 Downstream client WebSocket connection.
func (r *Room) AddClient(socket *gws.Conn) string {
	clientID := newClientID()
	client := NewClient(clientID, socket)

	r.mu.Lock()
	if r.pendingClients > 0 {
		r.pendingClients--
	}
	if r.closed {
		r.mu.Unlock()
		client.close(serviceClientClose)
		return clientID
	}
	r.clientsMu.Lock()
	r.clients[clientID] = client
	if socket != nil {
		r.connIDs[socket] = clientID
	}
	count := len(r.clients)
	r.clientsMu.Unlock()

	var sessionGeneration uint64
	switch {
	case r.douyinLive != nil:
		upstreamReady := r.upstreamReady
		r.mu.Unlock()
		go client.writeLoop(func() {
			r.closeClient(clientID, normalClientClose)
		})
		r.logger.Info("客户端连接到房间", "client_id", clientID, "room_id", r.id, "client_count", count)
		if upstreamReady {
			r.sendToClient(clientID, gws.OpcodeText, r.onlineStatusMessage())
		}
		return clientID
	case r.monitor != nil:
		statusUnknown := r.statusUnknown
		r.mu.Unlock()
		go client.writeLoop(func() {
			r.closeClient(clientID, normalClientClose)
		})
		r.logger.Info("客户端连接到房间", "client_id", clientID, "room_id", r.id, "client_count", count)
		if statusUnknown {
			r.sendToClient(clientID, gws.OpcodeText, r.statusUnknownMessage())
		} else {
			r.sendToClient(clientID, gws.OpcodeText, r.offlineStatusMessage())
		}
		return clientID
	case r.starting:
		r.mu.Unlock()
		go client.writeLoop(func() {
			r.closeClient(clientID, normalClientClose)
		})
		r.logger.Info("客户端连接到房间", "client_id", clientID, "room_id", r.id, "client_count", count)
		return clientID
	default:
		r.starting = true
		sessionGeneration = r.sessionGeneration
		r.mu.Unlock()
	}

	go client.writeLoop(func() {
		r.closeClient(clientID, normalClientClose)
	})

	r.logger.Info("客户端连接到房间", "client_id", clientID, "room_id", r.id, "client_count", count)

	// Do not hold the WebSocket upgrade/read-loop path while talking to Douyin.
	// 上游 HTTP 初始化可能耗时较长，必须异步执行，避免阻塞客户端握手。
	if !r.startTask(func() { r.initializeLiveSession(sessionGeneration) }) {
		r.closeClient(clientID, serviceClientClose)
	}
	return clientID
}

func (r *Room) initializeLiveSession(sessionGeneration uint64) {
	r.logger.Info("第一个客户端连接，正在检查直播状态", "room_id", r.id)
	err := r.startLiveSession(sessionGeneration)
	r.handleLiveSessionStartResult(sessionGeneration, err)
}

func (r *Room) handleLiveSessionStartResult(sessionGeneration uint64, err error) {
	if err == nil {
		if !r.clearStartingForGeneration(sessionGeneration) {
			return
		}
		r.logger.Info("直播连接初始化已提交，等待上游 WebSocket 握手", "room_id", r.id)
		return
	}
	if errors.Is(err, errRoomInactive) {
		if !r.clearStartingForGeneration(sessionGeneration) {
			return
		}
		if r.clientCount() == 0 {
			r.closeBackgroundWorkersIfIdle()
		} else {
			r.removeIfIdle()
		}
		return
	}
	if errors.Is(err, douyinLive.ErrRoomNotFound) {
		r.logger.Warn("直播间不存在，关闭客户端连接", "room_id", r.id, "err", err)
		if !r.closeClientsForFailedGeneration(sessionGeneration, invalidRoomClientClose) {
			return
		}
		r.removeIfIdle()
		return
	}
	if errors.Is(err, douyinLive.ErrLiveNotStarted) {
		monitor, clients, installed, ok := r.transitionToMonitorForGeneration(sessionGeneration, false)
		if !ok {
			return
		}
		if len(clients) == 0 {
			r.closeBackgroundWorkersIfIdle()
			return
		}
		r.logger.Info("当前未开播，进入后台轮询监控", "room_id", r.id)
		r.broadcastToClients(clients, r.offlineStatusMessage())
		if installed {
			r.launchMonitorLoop(monitor)
		}
		return
	}
	if errors.Is(err, douyinLive.ErrLiveStatusUnknown) {
		monitor, clients, installed, ok := r.transitionToMonitorForGeneration(sessionGeneration, true)
		if !ok {
			return
		}
		if len(clients) == 0 {
			r.closeBackgroundWorkersIfIdle()
			return
		}
		r.logger.Warn("暂时无法确认直播状态，保留客户端并进入轮询", "room_id", r.id, "err", err)
		r.broadcastToClients(clients, r.statusUnknownMessage())
		if installed {
			r.launchMonitorLoop(monitor)
		}
		return
	}

	r.logger.Error("启动抖音直播监听失败", "room_id", r.id, "err", err)
	if !r.closeClientsForFailedGeneration(sessionGeneration, liveStartFailedClientClose) {
		return
	}
	r.removeIfIdle()
}

// clearStartingForGeneration clears startup state only while the completing
// room-session generation is still current.
// clearStartingForGeneration 仅在启动结果仍属于当前房间会话代次时清除启动状态。
func (r *Room) clearStartingForGeneration(sessionGeneration uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.sessionGeneration != sessionGeneration {
		return false
	}
	r.starting = false
	return true
}

func (r *Room) writePong(socket *gws.Conn, payload []byte) bool {
	id, ok := r.clientIDForSocket(socket)
	if !ok {
		return false
	}
	client, ok := r.getClient(id)
	if !ok {
		return false
	}
	return client.writePong(payload) == nil
}

// RemoveClient 从房间移除并关闭指定客户端。
// RemoveClient removes and closes a client from the room.
// 参数/Parameters:
//   - clientID: 需要移除的客户端 ID。 Client ID to remove.
func (r *Room) RemoveClient(clientID string) {
	r.closeClient(clientID, normalClientClose)
}

// sendToClient 向指定客户端发送消息，队列满时关闭慢客户端。
// sendToClient sends a message to one client and closes slow clients when their queue is full.
// 参数/Parameters:
//   - clientID: 目标客户端 ID。 Target client ID.
//   - opcode: 要发送的 WebSocket 帧类型。 WebSocket frame opcode to send.
//   - payload: 要发送的消息载荷。 Message payload to send.
func (r *Room) sendToClient(clientID string, opcode gws.Opcode, payload []byte) {
	client, ok := r.getClient(clientID)
	if !ok {
		return
	}
	switch client.enqueueWithResult(opcode, payload) {
	case enqueueAccepted, enqueueClientClosed:
		return
	case enqueueMessageTooLarge:
		r.logger.Warn("跳过超过下游消息大小限制的消息", "client_id", clientID, "room_id", r.id, "payload_len", len(payload), "max_payload_len", maxClientMessageBytes)
		return
	}

	r.logger.Warn("客户端消费过慢，关闭连接", "client_id", clientID, "room_id", r.id)
	r.closeSlowClients([]string{clientID})
}

// closeAllClients 按指定关闭策略关闭并移除房间内所有客户端。
// closeAllClients closes and removes every client in the room using the specified directive.
// 参数/Parameters:
//   - directive: 最终业务消息和 WebSocket 关闭信息。 Final application message and WebSocket close information.
func (r *Room) closeAllClients(directive clientCloseDirective) {
	clients := r.clearClients()
	r.closeClientsAndWait(clients, directive)
}

// closeClientsAndWait starts every close handshake before waiting, then uses a
// single deadline for the whole batch. This preserves the final WebSocket close
// frame without making shutdown latency proportional to client count.
// closeClientsAndWait 先并发启动全部关闭握手，再用一个总超时等待整批客户端。
func (r *Room) closeClientsAndWait(clients []*Client, directive clientCloseDirective) {
	for _, client := range clients {
		if client != nil {
			client.beginClose(directive)
		}
	}
	if waitForClientClosures(clients, clientBatchCloseWaitTimeout) {
		return
	}
	for _, client := range clients {
		if client != nil {
			client.forceCloseTransport()
		}
	}
	if waitForClientClosures(clients, 250*time.Millisecond) {
		return
	}
	pending := 0
	for _, client := range clients {
		if client == nil {
			continue
		}
		select {
		case <-client.closeDone:
		default:
			pending++
		}
	}
	r.logger.Warn("等待客户端关闭握手超时，继续释放房间资源", "room_id", r.id, "pending_clients", pending)
}

func (c *Client) forceCloseTransport() {
	if c == nil || c.conn == nil {
		return
	}
	if connection := c.conn.NetConn(); connection != nil {
		_ = connection.SetWriteDeadline(time.Now())
		_ = connection.Close()
	}
}

func waitForClientClosures(clients []*Client, timeout time.Duration) bool {
	nonNilClients := 0
	for _, client := range clients {
		if client != nil {
			nonNilClients++
		}
	}
	if nonNilClients == 0 {
		return true
	}
	if timeout <= 0 {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, client := range clients {
		if client == nil {
			continue
		}
		select {
		case <-client.closeDone:
		case <-timer.C:
			return false
		}
	}
	return true
}

// closeClientsForFailedGeneration atomically retires a failed startup
// generation, detaches its retained probe, and removes only clients that joined
// that generation. Clients arriving after the retirement start on the next
// generation and are not touched by this stale completion path.
// closeClientsForFailedGeneration 原子退役启动失败的会话代次，并只关闭该代次已有客户端。
func (r *Room) closeClientsForFailedGeneration(sessionGeneration uint64, directive clientCloseDirective) bool {
	r.mu.Lock()
	if r.closed || r.sessionGeneration != sessionGeneration {
		r.mu.Unlock()
		return false
	}
	probe := r.probeLive
	r.probeLive = nil
	r.probeFailures = 0
	r.starting = false
	if r.monitor != nil && r.monitor.generation == sessionGeneration {
		r.monitor.stop()
		r.monitor = nil
	}
	r.sessionGeneration++
	clients := r.clearClients()
	r.mu.Unlock()

	if probe != nil {
		probe.Dispose()
	}
	r.closeClientsAndWait(clients, directive)
	return true
}

// Broadcast 向房间内所有客户端广播消息。
// Broadcast sends a message to every client in the room.
// 参数/Parameters:
//   - message: 要广播的消息字节。 Message bytes to broadcast.
func (r *Room) Broadcast(message []byte) {
	clients := r.snapshotClients()
	r.broadcastToClients(clients, message)
}

// broadcastToClients broadcasts only to an already captured client generation.
// broadcastToClients 仅向已经取得的客户端代次快照广播消息。
func (r *Room) broadcastToClients(clients []*Client, message []byte) {
	if len(clients) == 0 {
		return
	}
	if len(message) > maxClientMessageBytes {
		r.logger.Warn("跳过超过下游消息大小限制的广播消息", "room_id", r.id, "payload_len", len(message), "max_payload_len", maxClientMessageBytes)
		return
	}

	prepared := r.prepareBroadcast(clients, message)

	var slowClientIDs []string
	for _, client := range clients {
		outbound := outboundMessage{opcode: gws.OpcodeText, payload: message}
		if client.compress {
			outbound.prepared = prepared
		}
		result := client.enqueueMessage(outbound)
		if result == enqueueAccepted {
			continue
		}
		outbound.release()
		if result == enqueueClientClosed {
			continue
		}
		r.logger.Warn("客户端消费过慢，关闭连接", "client_id", client.id, "room_id", r.id)
		slowClientIDs = append(slowClientIDs, client.id)
	}
	if len(slowClientIDs) > 0 {
		r.closeSlowClients(slowClientIDs)
	}
}

func (r *Room) prepareBroadcast(clients []*Client, payload []byte) *preparedBroadcast {
	if len(clients) < 2 || len(payload) < downstreamCompressionThreshold {
		return nil
	}
	// shortcut: reserve for gws buffer rounding and DEFLATE expansion, use measured capacity when gws exposes it.
	reservedBytes := 4 * (int64(len(payload)) + 64)
	if reservedBytes > maxRoomPreparedFrameBytes {
		return nil
	}
	var compressedClients int64
	for _, client := range clients {
		if client.compress {
			compressedClients++
		}
	}
	if compressedClients < 2 {
		return nil
	}
	if r.preparedFrameBytes.Add(reservedBytes) > maxRoomPreparedFrameBytes {
		r.preparedFrameBytes.Add(-reservedBytes)
		return nil
	}
	prepared := &preparedBroadcast{
		frame:         gws.NewBroadcaster(gws.OpcodeText, payload),
		room:          r,
		reservedBytes: reservedBytes,
	}
	// Each eligible recipient releases its share on rejection, write, or close.
	prepared.remaining.Store(compressedClients)
	return prepared
}

// closeSlowClients removes all identified clients under one clients lock and
// tracks the shared close operation as a Room task. Broadcast returns without
// waiting, while Room.Close still waits for the task within its normal budget.
// closeSlowClients 批量摘除慢客户端，并把共享关闭流程纳入 Room 生命周期。
func (r *Room) closeSlowClients(clientIDs []string) {
	clients, remaining := r.removeClients(clientIDs)
	if len(clients) == 0 {
		return
	}
	task := func() {
		r.closeClientsAndWait(clients, slowClientClose)
		if remaining == 0 {
			r.logger.Info("最后一个客户端已断开，正在关闭后台监听", "room_id", r.id)
			r.closeBackgroundWorkersIfIdle()
		}
	}
	if !r.startTask(task) {
		task()
	}
}
