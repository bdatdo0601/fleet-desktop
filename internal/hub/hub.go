// Package hub manages outbound WebSocket connections from desktop-worker daemons,
// correlated JSON RPC calls, lease broadcasts, and multiplexed binary VNC streams.
package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
	"github.com/bdatdo0601/fleet-desktop/internal/ws"
)

var (
	// ErrNoWorker indicates no matching desktop-worker is currently connected.
	ErrNoWorker = errors.New("not_connected: no desktop-worker is connected")
	// ErrWorkerClosed indicates the worker disconnected while an operation was in flight.
	ErrWorkerClosed = errors.New("desktop-worker disconnected")
)

const (
	helloTimeout = 10 * time.Second
	pingInterval = 25 * time.Second
	pongTimeout  = 60 * time.Second
	vncQueueSize = 128
)

// WorkerInfo summarizes one connected desktop-worker for status APIs and MCP.
type WorkerInfo struct {
	WorkerID    string                   `json:"worker_id"`
	Hostname    string                   `json:"hostname"`
	Arch        string                   `json:"arch"`
	OS          string                   `json:"os"`
	Version     string                   `json:"version,omitempty"`
	Display     protocol.DisplayGeometry `json:"display"`
	Browsers    []string                 `json:"browsers,omitempty"`
	ATSPIReady  bool                     `json:"atspi_ready"`
	XTestReady  bool                     `json:"xtest_ready"`
	ConnectedAt time.Time                `json:"connected_at"`
}

// VNCStream represents one multiplexed browser noVNC session tunneled to a worker's Xvnc.
type VNCStream struct {
	StreamID uint32
	recvCh   chan []byte
	worker   *workerConn
	closeMu  sync.Mutex
	closed   bool
}

// Recv returns the channel delivering raw RFB bytes from the VM Xvnc server.
func (s *VNCStream) Recv() <-chan []byte {
	return s.recvCh
}

// Send forwards raw RFB bytes from the browser noVNC client to the VM Xvnc server.
func (s *VNCStream) Send(rfb []byte) error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return ErrWorkerClosed
	}
	s.closeMu.Unlock()
	frame, err := protocol.EncodeBinaryFrame(protocol.KindVNCClient, float64(time.Now().UnixNano())/1e9, s.StreamID, rfb)
	if err != nil {
		return err
	}
	return s.worker.conn.WriteBinary(frame)
}

// Close closes the VNC stream and notifies the worker to close its local Xvnc TCP socket.
func (s *VNCStream) Close() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	s.closeMu.Unlock()

	s.worker.removeVNCStream(s.StreamID, true)
}

type workerConn struct {
	info      WorkerInfo
	conn      *ws.Conn
	hub       *Hub
	done      chan struct{}
	closeOnce sync.Once

	pendingMu sync.Mutex
	pending   map[string]chan protocol.RPCResponseEnvelope

	capMu   sync.Mutex
	capBuf  map[uint32][]byte
	capWait map[uint32]chan []byte

	vncMu      sync.Mutex
	vncStreams map[uint32]*VNCStream
}

func (w *workerConn) sendEnvelope(env protocol.Envelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return w.conn.WriteText(raw)
}

func (w *workerConn) failAllPending() {
	w.pendingMu.Lock()
	for id, ch := range w.pending {
		delete(w.pending, id)
		close(ch)
	}
	w.pendingMu.Unlock()

	w.capMu.Lock()
	for seq, ch := range w.capWait {
		delete(w.capWait, seq)
		close(ch)
	}
	w.capBuf = make(map[uint32][]byte)
	w.capMu.Unlock()

	w.vncMu.Lock()
	streams := make([]*VNCStream, 0, len(w.vncStreams))
	for id, st := range w.vncStreams {
		delete(w.vncStreams, id)
		streams = append(streams, st)
	}
	w.vncMu.Unlock()
	for _, st := range streams {
		st.closeMu.Lock()
		if !st.closed {
			st.closed = true
			close(st.recvCh)
		}
		st.closeMu.Unlock()
	}
}

func (w *workerConn) removeVNCStream(streamID uint32, notifyWorker bool) {
	w.vncMu.Lock()
	st, ok := w.vncStreams[streamID]
	if ok {
		delete(w.vncStreams, streamID)
	}
	w.vncMu.Unlock()
	if !ok {
		return
	}
	st.closeMu.Lock()
	st.closed = true
	close(st.recvCh)
	st.closeMu.Unlock()
	if notifyWorker {
		data, _ := json.Marshal(protocol.VNCStreamControl{Action: "close", StreamID: streamID})
		_ = w.sendEnvelope(protocol.Envelope{
			Type: protocol.MsgVNCStream,
			TS:   float64(time.Now().UnixNano()) / 1e9,
			Data: data,
		})
	}
}

func (w *workerConn) shutdown() {
	w.closeOnce.Do(func() {
		close(w.done)
		_ = w.conn.Close()
		w.failAllPending()
	})
}

// Hub tracks live desktop-worker connections and routes RPC, lease, and VNC traffic.
type Hub struct {
	token       string
	cfgMgr      *config.Manager
	leaseMgr    *lease.Manager
	nowFn       func() time.Time
	reqCounter  atomic.Uint64
	vncCounter  atomic.Uint32
	mu          sync.RWMutex
	workers     map[string]*workerConn
	defaultName string
}

// Options configures a worker Hub.
type Options struct {
	WorkerToken string
	Config      *config.Manager
	Lease       *lease.Manager
	NowFn       func() time.Time
}

// New constructs a Hub and hooks preemptive lease broadcasts when Lease is non-nil.
func New(opts Options) *Hub {
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	h := &Hub{
		token:    strings.TrimSpace(opts.WorkerToken),
		cfgMgr:   opts.Config,
		leaseMgr: opts.Lease,
		nowFn:    nowFn,
		workers:  make(map[string]*workerConn),
	}
	if opts.Lease != nil {
		opts.Lease.SetChangeHook(func(st lease.State) {
			h.BroadcastLease(st)
		})
	}
	return h
}

// Connected reports whether at least one desktop-worker is connected.
func (h *Hub) Connected() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.workers) > 0
}

// Workers returns a deterministic list of all connected workers.
func (h *Hub) Workers() []WorkerInfo {
	h.mu.RLock()
	out := make([]WorkerInfo, 0, len(h.workers))
	for _, w := range h.workers {
		out = append(out, w.info)
	}
	h.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerID < out[j].WorkerID })
	return out
}

func (h *Hub) selectWorker(workerID string) (*workerConn, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	id := strings.TrimSpace(workerID)
	if id != "" {
		if w, ok := h.workers[id]; ok {
			return w, nil
		}
		return nil, fmt.Errorf("%w (%q)", ErrNoWorker, id)
	}
	if h.defaultName != "" {
		if w, ok := h.workers[h.defaultName]; ok {
			return w, nil
		}
	}
	for _, w := range h.workers {
		return w, nil
	}
	return nil, ErrNoWorker
}

// ServeWorkerWS authenticates and serves an outbound desktop-worker WebSocket connection.
func (h *Hub) ServeWorkerWS(w http.ResponseWriter, r *http.Request) {
	if !h.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		http.Error(w, "websocket upgrade failed: "+err.Error(), http.StatusBadRequest)
		return
	}

	helloCtx, cancel := context.WithTimeout(r.Context(), helloTimeout)
	op, raw, err := conn.ReadMessage(helloCtx)
	cancel()
	if err != nil || op != ws.OpcodeText {
		_ = conn.Close()
		return
	}
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != protocol.MsgWorkerHello {
		_ = conn.Close()
		return
	}
	var hello protocol.WorkerHello
	if err := json.Unmarshal(env.Data, &hello); err != nil || strings.TrimSpace(hello.WorkerID) == "" {
		_ = conn.Close()
		return
	}

	wc := &workerConn{
		info: WorkerInfo{
			WorkerID:    strings.TrimSpace(hello.WorkerID),
			Hostname:    strings.TrimSpace(hello.Hostname),
			Arch:        strings.TrimSpace(hello.Arch),
			OS:          strings.TrimSpace(hello.OS),
			Version:     strings.TrimSpace(hello.Version),
			Display:     hello.Display,
			Browsers:    append([]string(nil), hello.Browsers...),
			ATSPIReady:  hello.ATSPIReady,
			XTestReady:  hello.XTestReady,
			ConnectedAt: h.nowFn(),
		},
		conn:       conn,
		hub:        h,
		done:       make(chan struct{}),
		pending:    make(map[string]chan protocol.RPCResponseEnvelope),
		capBuf:     make(map[uint32][]byte),
		capWait:    make(map[uint32]chan []byte),
		vncStreams: make(map[uint32]*VNCStream),
	}

	idleStop := 600
	if h.cfgMgr != nil {
		idleStop = h.cfgMgr.Config().VM.IdleBrowserStopSeconds
	}
	welcomeData, _ := json.Marshal(protocol.PluginWelcome{
		OK:                 true,
		ProtocolVersion:    protocol.ProtocolVersion,
		IdleBrowserStopSec: idleStop,
		MaxJPEGWidth:       1280,
	})
	if err := wc.sendEnvelope(protocol.Envelope{
		Type: protocol.MsgPluginWelcome,
		ID:   env.ID,
		TS:   float64(h.nowFn().UnixNano()) / 1e9,
		Data: welcomeData,
	}); err != nil {
		wc.shutdown()
		return
	}

	h.register(wc)
	defer h.unregister(wc)

	if h.leaseMgr != nil {
		h.sendLeaseTo(wc, h.leaseMgr.State())
	}

	conn.SetPongTimeout(pongTimeout)
	go h.pingLoop(wc)
	h.readLoop(r.Context(), wc)
}

func (h *Hub) authorize(r *http.Request) bool {
	if h.token == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	got := strings.TrimSpace(auth[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

func (h *Hub) register(wc *workerConn) {
	h.mu.Lock()
	prev := h.workers[wc.info.WorkerID]
	h.workers[wc.info.WorkerID] = wc
	h.defaultName = wc.info.WorkerID
	h.mu.Unlock()
	if prev != nil {
		prev.shutdown()
	}
}

func (h *Hub) unregister(wc *workerConn) {
	h.mu.Lock()
	if cur, ok := h.workers[wc.info.WorkerID]; ok && cur == wc {
		delete(h.workers, wc.info.WorkerID)
		if h.defaultName == wc.info.WorkerID {
			h.defaultName = ""
			for id := range h.workers {
				h.defaultName = id
				break
			}
		}
	}
	h.mu.Unlock()
	wc.shutdown()
}

func (h *Hub) pingLoop(wc *workerConn) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-wc.done:
			return
		case <-ticker.C:
			if err := wc.conn.WritePing([]byte("hb")); err != nil {
				wc.shutdown()
				return
			}
		}
	}
}

func (h *Hub) readLoop(ctx context.Context, wc *workerConn) {
	for {
		op, payload, err := wc.conn.ReadMessage(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				wc.shutdown()
			}
			return
		}
		switch op {
		case ws.OpcodeText:
			h.handleTextFrame(wc, payload)
		case ws.OpcodeBinary:
			h.handleBinaryFrame(wc, payload)
		}
	}
}

func (h *Hub) handleTextFrame(wc *workerConn, raw []byte) {
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	switch env.Type {
	case protocol.MsgRPCResponse:
		var resp protocol.RPCResponseEnvelope
		if err := json.Unmarshal(env.Data, &resp); err != nil {
			return
		}
		wc.pendingMu.Lock()
		ch, ok := wc.pending[env.ID]
		if ok {
			delete(wc.pending, env.ID)
		}
		wc.pendingMu.Unlock()
		if ok {
			ch <- resp
			close(ch)
		}
	case protocol.MsgVNCStream:
		var ctrl protocol.VNCStreamControl
		if err := json.Unmarshal(env.Data, &ctrl); err != nil {
			return
		}
		if ctrl.Action == "close" {
			wc.removeVNCStream(ctrl.StreamID, false)
		}
	}
}

func (h *Hub) handleBinaryFrame(wc *workerConn, raw []byte) {
	kind, _, seq, payload, err := protocol.DecodeBinaryFrame(raw)
	if err != nil {
		return
	}
	switch kind {
	case protocol.KindScreenJPEG, protocol.KindCropJPEG:
		buf := make([]byte, len(payload))
		copy(buf, payload)
		wc.capMu.Lock()
		if ch, waiting := wc.capWait[seq]; waiting {
			delete(wc.capWait, seq)
			ch <- buf
			close(ch)
		} else {
			if len(wc.capBuf) >= 8 {
				for k := range wc.capBuf {
					delete(wc.capBuf, k)
					break
				}
			}
			wc.capBuf[seq] = buf
		}
		wc.capMu.Unlock()
	case protocol.KindVNCServer:
		wc.vncMu.Lock()
		st, ok := wc.vncStreams[seq]
		if ok {
			buf := make([]byte, len(payload))
			copy(buf, payload)
			st.closeMu.Lock()
			if !st.closed {
				select {
				case st.recvCh <- buf:
				default:
				}
			}
			st.closeMu.Unlock()
		}
		wc.vncMu.Unlock()
	}
}

// CaptureScreen executes screen.capture and returns both metadata and the correlated JPEG bytes.
func (h *Hub) CaptureScreen(ctx context.Context, workerID string, req protocol.CaptureRequest) (*protocol.CaptureResponse, []byte, error) {
	wc, err := h.selectWorker(workerID)
	if err != nil {
		return nil, nil, err
	}
	var resp protocol.CaptureResponse
	if err := h.Call(ctx, wc.info.WorkerID, protocol.MsgScreenCapture, req, &resp); err != nil {
		return nil, nil, err
	}
	wc.capMu.Lock()
	if buf, ok := wc.capBuf[resp.BinarySeq]; ok {
		delete(wc.capBuf, resp.BinarySeq)
		wc.capMu.Unlock()
		return &resp, buf, nil
	}
	ch := make(chan []byte, 1)
	wc.capWait[resp.BinarySeq] = ch
	wc.capMu.Unlock()

	select {
	case <-ctx.Done():
		wc.capMu.Lock()
		delete(wc.capWait, resp.BinarySeq)
		wc.capMu.Unlock()
		return nil, nil, ctx.Err()
	case buf, ok := <-ch:
		if !ok {
			return nil, nil, ErrWorkerClosed
		}
		return &resp, buf, nil
	}
}

// BroadcastLease pushes a lease.update message to every connected worker.
func (h *Hub) BroadcastLease(st lease.State) {
	h.mu.RLock()
	list := make([]*workerConn, 0, len(h.workers))
	for _, wc := range h.workers {
		list = append(list, wc)
	}
	h.mu.RUnlock()
	for _, wc := range list {
		h.sendLeaseTo(wc, st)
	}
}

func (h *Hub) sendLeaseTo(wc *workerConn, st lease.State) {
	data, _ := json.Marshal(protocol.LeaseUpdate{
		LeaseEpoch: st.Epoch,
		Owner:      st.Owner,
		RunID:      st.RunID,
		Reason:     st.Reason,
	})
	_ = wc.sendEnvelope(protocol.Envelope{
		Type: protocol.MsgLeaseUpdate,
		TS:   float64(h.nowFn().UnixNano()) / 1e9,
		Data: data,
	})
}

// Call executes a correlated JSON RPC call against the selected worker.
func (h *Hub) Call(ctx context.Context, workerID, msgType string, req, respOut any) error {
	wc, err := h.selectWorker(workerID)
	if err != nil {
		return err
	}
	reqID := fmt.Sprintf("req_%d", h.reqCounter.Add(1))
	var rawData json.RawMessage
	if req != nil {
		b, mErr := json.Marshal(req)
		if mErr != nil {
			return mErr
		}
		rawData = b
	}

	ch := make(chan protocol.RPCResponseEnvelope, 1)
	wc.pendingMu.Lock()
	select {
	case <-wc.done:
		wc.pendingMu.Unlock()
		return ErrWorkerClosed
	default:
		wc.pending[reqID] = ch
	}
	wc.pendingMu.Unlock()

	if err := wc.sendEnvelope(protocol.Envelope{
		Type: msgType,
		ID:   reqID,
		TS:   float64(h.nowFn().UnixNano()) / 1e9,
		Data: rawData,
	}); err != nil {
		wc.pendingMu.Lock()
		delete(wc.pending, reqID)
		wc.pendingMu.Unlock()
		return err
	}

	select {
	case <-ctx.Done():
		wc.pendingMu.Lock()
		delete(wc.pending, reqID)
		wc.pendingMu.Unlock()
		return ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return ErrWorkerClosed
		}
		if !resp.OK {
			if resp.Error == "" {
				return errors.New("worker RPC failed")
			}
			return errors.New(resp.Error)
		}
		if respOut != nil && len(resp.Data) > 0 {
			return json.Unmarshal(resp.Data, respOut)
		}
		return nil
	}
}

// OpenVNC opens a multiplexed RFB VNC stream on the selected worker.
func (h *Hub) OpenVNC(ctx context.Context, workerID string) (*VNCStream, error) {
	wc, err := h.selectWorker(workerID)
	if err != nil {
		return nil, err
	}
	streamID := h.vncCounter.Add(1)
	st := &VNCStream{
		StreamID: streamID,
		recvCh:   make(chan []byte, vncQueueSize),
		worker:   wc,
	}
	wc.vncMu.Lock()
	select {
	case <-wc.done:
		wc.vncMu.Unlock()
		return nil, ErrWorkerClosed
	default:
		wc.vncStreams[streamID] = st
	}
	wc.vncMu.Unlock()

	var ack protocol.VNCStreamControl
	if err := h.Call(ctx, wc.info.WorkerID, protocol.MsgVNCStream, protocol.VNCStreamControl{
		Action:   "open",
		StreamID: streamID,
	}, &ack); err != nil {
		wc.removeVNCStream(streamID, false)
		return nil, err
	}
	return st, nil
}
