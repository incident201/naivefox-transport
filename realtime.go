package transport

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/gorilla/websocket"
	"github.com/incident201/naivefox-transport/internal/cell"
	"github.com/incident201/naivefox-transport/internal/mux"
)

const realtimeProtocol = "naivefox"

const realtimeCreditFloor = 8192 - cell.Header - cell.FrameHeader

const packetPadThreshold = 8192

// packetPaddedCapacity adds bounded cryptographic random padding to small and
// handshake-sized packet cells (< 8 KiB) to obscure inner TLS/control lengths
// and avoid fixed-size spikes, while leaving bulk cells (>= 8 KiB) unpadded.
func packetPaddedCapacity(used int) int {
	if used >= packetPadThreshold || used >= cell.PacketMaxCell {
		return used
	}
	var raw [2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return used
	}
	r := int(binary.BigEndian.Uint16(raw[:]))
	var pad int
	if used < 512 {
		pad = 32 + r%385 // 32..416 bytes
	} else {
		pad = 64 + r%513 // 64..576 bytes
	}
	return min(used+pad, cell.PacketMaxCell)
}

func realtimeFramedBytes(pressure mux.Pressure) int64 {
	// An omitted ACK must not demote credit returned by a full cell.
	return pressure.Bytes + pressure.FrameOverhead + cell.Header + cell.FrameHeader
}

func realtimeReadyDownCapacity(pressure mux.Pressure) int {
	if pressure.Bytes == 0 {
		return 512
	}
	size := realtimeFramedBytes(pressure)
	switch {
	case size >= cell.MaxCell:
		return cell.MaxCell
	case size >= 65536:
		return 65536
	default:
		return 8192
	}
}

func realtimeCoalescingDownCapacity(bytes int64) int {
	switch {
	case bytes >= 131072:
		return cell.MaxCell
	case bytes >= 32768:
		return 65536
	case bytes > 0:
		return 8192
	default:
		return 512
	}
}

func startupPath(round int) string {
	if round < 4 || round >= 18 {
		return "/api/events/brief"
	}
	if round < 6 {
		return "/api/events/state"
	}
	return "/media/chunk/" + strconv.Itoa(round)
}

func (t *Transport) realtime(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	s, err := t.getSession(w, r)
	if err != nil {
		return t.decline(w, r, next)
	}
	s.mu.Lock()
	authed := s.authed
	s.mu.Unlock()
	if !authed {
		return t.decline(w, r, next)
	}
	if r.Method != http.MethodGet || r.ProtoMajor != 1 || r.TLS == nil {
		t.reject(w)
		return nil
	}
	protocol := ""
	for _, offered := range websocket.Subprotocols(r) {
		if offered == realtimeProtocol {
			protocol = realtimeProtocol
			break
		}
	}
	s.mu.Lock()
	ready := !s.h3 && protocol != "" && !s.realtime && !s.startupInvalid && time.Now().Before(s.startupDeadline) && s.startupSteps == 40 && s.up >= 20 && s.down >= 20
	select {
	case <-s.peer.Done():
		ready = false
	default:
	}
	if ready {
		s.realtime = true
		s.clearStartupLocked()
	}
	s.mu.Unlock()
	if !ready {
		t.reject(w)
		return nil
	}
	upgrader := websocket.Upgrader{
		Subprotocols:   []string{protocol},
		ReadBufferSize: 4096, WriteBufferSize: 4096,
		EnableCompression: false,
		CheckOrigin: func(request *http.Request) bool {
			origin, err := url.Parse(request.Header.Get("Origin"))
			return err == nil && origin.Scheme == "https" && origin.Host == request.Host && origin.User == nil && origin.Path == "" && origin.RawQuery == "" && origin.Fragment == ""
		},
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.close()
		return nil
	}
	s.mu.Lock()
	s.realtimeConn = conn
	s.wsStartupUp, s.wsStartupDown = s.up, s.down
	startupUp, startupDown := s.up, s.down
	s.mu.Unlock()
	t.mu.Lock()
	if t.stats.WSOpened == 0 {
		t.stats.WSStartupMinUp, t.stats.WSStartupMinDown = startupUp, startupDown
	} else {
		t.stats.WSStartupMinUp = min(t.stats.WSStartupMinUp, startupUp)
		t.stats.WSStartupMinDown = min(t.stats.WSStartupMinDown, startupDown)
	}
	t.stats.WSOpened++
	if t.stats.WSCellCapacities == nil {
		t.stats.WSCellCapacities = make(map[string]uint64)
	}
	if t.stats.WSSubprotocols == nil {
		t.stats.WSSubprotocols = make(map[string]uint64)
	}

	t.stats.WSSubprotocols[protocol]++
	t.stats.Requests["GET /api/realtime"]++
	t.stats.Protocols["HTTP/1.1"]++
	t.mu.Unlock()
	defer func() { t.mu.Lock(); t.stats.WSClosed++; t.mu.Unlock() }()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer s.close()
	conn.SetReadLimit(cell.MaxCell)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer cancel()
		defer conn.Close()
		for {
			conn.SetReadDeadline(time.Now().Add(75 * time.Second))
			kind, body, err := conn.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || t.receiveRealtime(s, body) != nil {
				return
			}
		}
	}()
	t.writeRealtime(ctx, conn, s, 25*time.Second)
	conn.Close()
	<-readerDone
	return nil
}

func (t *Transport) receiveRealtime(s *session, body []byte) error {
	if s.packet {
		if len(body) < cell.Header || len(body) > cell.PacketMaxCell {
			return errors.New("realtime capacity")
		}
	} else if len(body) != 512 && len(body) != 4096 && len(body) != 16384 && len(body) != 131072 {
		return errors.New("realtime capacity")
	}
	sequence, frames, filler, err := cell.Decode(body)
	if err != nil {
		return err
	}
	useful, opens, hasFin := uint64(0), uint64(0), false
	for _, frame := range frames {
		if frame.Kind == cell.Auth || frame.Kind == cell.Ack || frame.Kind == cell.Hello || frame.Stream == 0 {
			return errors.New("realtime control")
		}
		if frame.Kind == cell.Data {
			useful += uint64(len(frame.Body))
		}
		if frame.Kind == cell.Open {
			opens++
		}
		if frame.Kind == cell.Fin {
			hasFin = true
		}
	}
	s.mu.Lock()
	if sequence != s.up || s.up == ^uint32(0) || (!s.authed && len(frames) != 0) {
		s.mu.Unlock()
		return errors.New("realtime sequence or authentication")
	}
	if err := s.peer.Receive(frames); err != nil {
		s.mu.Unlock()
		return err
	}
	s.up++
	s.last = time.Now()

	// Packet uploads already receive authenticated HTTP receipts; Kind::Ack is
	// only needed to confirm FIN application in the mux for stream retirement.
	if (s.packet && hasFin) || (!s.packet && len(frames) != 0) {
		s.ackPending, s.ackSequence = true, sequence
	}
	s.mu.Unlock()
	if !s.packet || hasFin {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	t.mu.Lock()
	if s.packet {
		t.stats.PacketUploads++
	} else if s.h3 {
		t.stats.H3Uploads++
	} else {
		t.stats.WSMessagesIn++
		t.stats.WSCellCapacities["in "+strconv.Itoa(len(body))]++
	}

	t.stats.UploadBytes += uint64(len(body))
	t.stats.UploadFiller += uint64(filler)
	t.stats.UploadUseful += useful
	if !s.h3 && !s.packet {
		t.stats.WSUploadBytes += uint64(len(body))
		t.stats.WSUploadFiller += uint64(filler)
		t.stats.WSUploadUseful += useful
	}
	t.stats.Opens += opens
	t.mu.Unlock()
	return nil
}

func (s *session) maxDownCell() int {
	if s.packet {
		return cell.PacketMaxCell
	}
	if s.h3 {
		return 65536
	}
	return cell.MaxCell
}

func (s *session) readyDownCapacity(pressure mux.Pressure) int {
	if s.h3 && realtimeFramedBytes(pressure) <= 512 {
		return 512
	}
	return min(realtimeReadyDownCapacity(pressure), s.maxDownCell())
}

func waitRealtimeCoalesce(ctx context.Context, s *session, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-s.peer.Done():
			return false
		default:
		}
		pressure := s.peer.PressureWithCreditFloor(realtimeCreditFloor)
		if pressure.Bytes == 0 || realtimeReadyDownCapacity(pressure) >= s.maxDownCell() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.peer.Done():
			return false
		case <-timer.C:
			return true
		case <-s.peer.Changes():
		case <-s.wake:
		}
	}
}

func (t *Transport) writeRealtime(ctx context.Context, conn *websocket.Conn, s *session, idleInterval time.Duration) {
	t.writeCells(ctx, s, idleInterval, func(body []byte) error {
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		return conn.WriteMessage(websocket.BinaryMessage, body)
	})
}

func (t *Transport) writeCells(ctx context.Context, s *session, idleInterval time.Duration, write func([]byte) error) {
	firstDelay := idleInterval
	if s.h3 {
		firstDelay = 0
	}
	heartbeat := time.NewTimer(firstDelay)
	defer heartbeat.Stop()
	var batchUntil time.Time
	for {
		idleHeartbeat := false
		pressure := s.peer.PressureWithCreditFloor(realtimeCreditFloor)
		s.mu.Lock()
		ack := s.ackPending
		s.mu.Unlock()
		if pressure.Bytes == 0 && pressure.Controls == 0 && !ack {
			select {
			case <-ctx.Done():
				return
			case <-s.peer.Done():
				return
			case <-heartbeat.C:
				idleHeartbeat = true
			case <-s.peer.Changes():
				continue
			case <-s.wake:
				continue
			}
		} else if s.packet {
			if batchUntil.IsZero() {
				batchUntil = time.Now().Add(packetBatchInterval)
			}
			if !waitPacketBatch(ctx, s, batchUntil) {
				return
			}
		} else if pressure.Bytes > 0 && s.readyDownCapacity(pressure) != 512 && realtimeFramedBytes(pressure) < int64(min(realtimeCoalescingDownCapacity(pressure.Bytes), s.maxDownCell())) {
			if !waitRealtimeCoalesce(ctx, s, 2*time.Millisecond) {
				return
			}
		}

		s.mu.Lock()
		pressure = s.peer.PressureWithCreditFloor(realtimeCreditFloor)
		if s.down == ^uint32(0) {
			s.mu.Unlock()
			return
		}
		if !idleHeartbeat && pressure.Bytes == 0 && pressure.Controls == 0 && !s.ackPending {
			s.mu.Unlock()
			continue
		}
		capacity := s.readyDownCapacity(pressure)
		if s.packet {
			capacity = cell.PacketMaxCell
		}
		frames := []cell.Frame{}
		budget := capacity - cell.Header
		if s.ackPending {
			frames = append(frames, cell.Frame{Kind: cell.Ack, Sequence: s.ackSequence})
			budget -= cell.FrameHeader
			s.ackPending = false
		}
		if pressure.Bytes == 0 {
			frames = append(frames, s.peer.TakeControls(budget)...)
		} else {
			frames = append(frames, s.peer.Take(budget)...)
		}
		if len(frames) == 0 && !idleHeartbeat {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-s.peer.Done():
				return
			case <-s.peer.Changes():
			case <-s.wake:
			}
			continue
		}
		used, useful := cell.Header, uint64(0)
		for _, frame := range frames {
			used += frame.Size()
			if frame.Kind == cell.Data {
				useful += uint64(len(frame.Body))
			}
		}
		if s.packet {
			capacity = packetPaddedCapacity(used)
		}
		body, err := cell.Encode(s.down, capacity, frames)
		if err == nil {
			s.down++
			s.last = time.Now()
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
		if err := write(body); err != nil {
			return
		}
		t.mu.Lock()
		if idleHeartbeat && len(frames) == 0 {
			t.stats.IdleHeartbeats++
		}
		if s.packet {
			t.stats.PacketDownloads++
		} else if s.h3 {
			t.stats.H3Downloads++
		} else {
			t.stats.WSMessagesOut++
			t.stats.WSCellCapacities["out "+strconv.Itoa(capacity)]++
		}

		t.stats.DownloadBytes += uint64(len(body))
		t.stats.DownloadFiller += uint64(len(body) - used)
		t.stats.DownloadUseful += useful
		if !s.h3 && !s.packet {
			t.stats.WSDownloadBytes += uint64(len(body))
			t.stats.WSDownloadFiller += uint64(len(body) - used)
			t.stats.WSDownloadUseful += useful
		}
		t.stats.CellCapacities[strconv.Itoa(capacity)]++
		t.mu.Unlock()
		if s.packet {
			if remaining := s.peer.PressureWithCreditFloor(realtimeCreditFloor); remaining.Bytes == 0 || remaining.Queued > remaining.Bytes ||
				realtimeFramedBytes(remaining) < int64(cell.PacketMaxCell) {
				batchUntil = time.Time{}
			}
		}
		heartbeat.Reset(idleInterval)
	}
}
