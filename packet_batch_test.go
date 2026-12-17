package transport

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/incident201/naivefox-transport/internal/cell"
	"github.com/incident201/naivefox-transport/internal/mux"
)

type packetBatchCell struct {
	capacity int
	frames   []cell.Frame
	at       time.Time
}

func packetBatchWriter(t *testing.T, s *session, interval time.Duration) <-chan packetBatchCell {
	t.Helper()
	previous := packetBatchInterval
	packetBatchInterval = interval
	module := &Transport{stats: counters{WSCellCapacities: make(map[string]uint64), CellCapacities: make(map[string]uint64)}}
	ctx, cancel := context.WithCancel(context.Background())
	cells := make(chan packetBatchCell, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		module.writeCells(ctx, s, time.Hour, func(body []byte) error {
			_, frames, _, err := cell.Decode(body)
			if err != nil {
				return err
			}
			cells <- packetBatchCell{len(body), frames, time.Now()}
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done; packetBatchInterval = previous })
	return cells
}

func TestPacketBatchDrainsFullCellsWithoutPerCellWindows(t *testing.T) {
	const size = 2*cell.PacketMaxCell + 5000
	const interval = 100 * time.Millisecond
	peer := mux.NewPacket(nil)
	app, target := net.Pipe()
	if _, err := peer.Open(target, "localhost:443"); err != nil {
		t.Fatal(err)
	}
	peer.Take(4096)
	t.Cleanup(func() { app.Close(); peer.Close() })
	s := &session{peer: peer, wake: make(chan struct{}, 1), packet: true, realtime: true}
	cells := packetBatchWriter(t, s, interval)
	start := time.Now()
	go app.Write(bytes.Repeat([]byte{1}, size))
	received := 0
	for received < size {
		select {
		case next := <-cells:
			if next.capacity > cell.PacketMaxCell {
				t.Fatalf("cell exceeded packet max: %d", next.capacity)
			}
			for _, frame := range next.frames {
				if frame.Kind == cell.Data {
					received += len(frame.Body)
				}
			}
			if received >= size {
				elapsed := next.at.Sub(start)
				// Full cells bypass batching; only the final partial tail waits one window.
				if elapsed >= 2*interval {
					t.Fatalf("backlog drained after %v, want < %v", elapsed, 2*interval)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("backlog stalled after %d bytes", received)
		}
	}
}

func TestPacketOpenedBypassesBatch(t *testing.T) {
	local, remote := net.Pipe()
	t.Cleanup(func() { local.Close(); remote.Close() })
	peer := mux.NewHTTP3(func(context.Context, string) (net.Conn, error) { return local, nil })
	t.Cleanup(peer.Close)
	s := &session{peer: peer, wake: make(chan struct{}, 1), packet: true, realtime: true}
	cells := packetBatchWriter(t, s, time.Hour)
	if err := peer.Receive([]cell.Frame{{Kind: cell.Open, Stream: 1, Body: []byte("localhost:443")}}); err != nil {
		t.Fatal(err)
	}
	select {
	case next := <-cells:
		if len(next.frames) != 1 || next.frames[0].Kind != cell.Opened || next.frames[0].Stream != 1 {
			t.Fatal("OPENED cell")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OPENED waited for the packet batch window")
	}
}

func TestPacketAcknowledgementStillBatches(t *testing.T) {
	peer := mux.NewHTTP3(nil)
	t.Cleanup(peer.Close)
	s := &session{peer: peer, wake: make(chan struct{}, 1), packet: true, realtime: true}
	cells := packetBatchWriter(t, s, time.Hour)
	s.mu.Lock()
	s.ackPending, s.ackSequence = true, 1
	s.mu.Unlock()
	s.wake <- struct{}{}
	select {
	case <-cells:
		t.Fatal("ACK-only cell bypassed the packet batch window")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestPacketCreditLimitedBacklogKeepsPerCellBatching(t *testing.T) {
	const interval = 200 * time.Millisecond
	peer := mux.NewHTTP3(nil)
	app, target := net.Pipe()
	id, err := peer.Open(target, "localhost:443")
	if err != nil {
		t.Fatal(err)
	}
	peer.Take(4096)
	t.Cleanup(func() { app.Close(); peer.Close() })
	s := &session{peer: peer, wake: make(chan struct{}, 1), packet: true, realtime: true}
	cells := packetBatchWriter(t, s, interval)
	go app.Write(bytes.Repeat([]byte{1}, cell.HTTP3Window+100000))
	received := 0
	collect := func(limit int) time.Time {
		for {
			select {
			case next := <-cells:
				for _, frame := range next.frames {
					if frame.Kind == cell.Data {
						received += len(frame.Body)
					}
				}
				if received >= limit {
					return next.at
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("credit-limited transfer stalled after %d bytes", received)
			}
		}
	}
	// The remaining credit falls below the floor, which blocks the stream.
	collect(cell.HTTP3Window - realtimeCreditFloor)
	granted, before := time.Now(), received
	if err := peer.Receive([]cell.Frame{{Kind: cell.Credit, Stream: id, Body: cell.Uint32(20000)}}); err != nil {
		t.Fatal(err)
	}
	// A small grant still coalesces within one batch window (exact-fit cell sends all 20000 bytes at once).
	if elapsed := collect(before + 16000).Sub(granted); elapsed < interval/2 {
		t.Fatalf("credit-limited cell was sent after %v without batching", elapsed)
	}
}

func TestPacketMaxCellFitsInSingleReplayBlockWithoutFiller(t *testing.T) {
	c := newPacketTest(t, true)
	c.bootstrap()
	c.module.packetMu.Lock()
	p := c.module.packets[c.id]
	c.module.packetMu.Unlock()
	payload := bytes.Repeat([]byte{0x5a}, cell.PacketMaxData)
	body, err := cell.Encode(1, cell.PacketMaxCell, []cell.Frame{{Kind: cell.Data, Stream: 1, Body: payload}})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != cell.PacketMaxCell {
		t.Fatalf("unexpected cell len %d", len(body))
	}
	_, before := p.raw.Usage()
	p.raw.Cork()
	if err := writePacketCell(p.tls, body); err != nil {
		t.Fatal(err)
	}
	if err := p.raw.Uncork(); err != nil {
		t.Fatal(err)
	}
	_, after := p.raw.Usage()
	if added := after - before; added <= cell.PacketMaxCell || added > 65536 {
		t.Fatalf("65344-byte cell ciphertext=%d did not fit in one 64 KiB block", added)
	}
}

func TestPacketAdaptivePaddingProtectsSmallCellsAndSkipsBulk(t *testing.T) {
	seen := make(map[int]bool)
	for range 32 {
		c := packetPaddedCapacity(36)
		if c < 36+32 || c > 36+416 {
			t.Fatalf("small cell pad out of range: %d", c)
		}
		seen[c] = true
	}
	if len(seen) < 4 {
		t.Fatalf("small cell padding was not randomized: %d unique sizes", len(seen))
	}
	for range 16 {
		c := packetPaddedCapacity(1500)
		if c < 1500+64 || c > 1500+576 {
			t.Fatalf("handshake cell pad out of range: %d", c)
		}
	}
	for _, bulk := range []int{8192, 16384, cell.PacketMaxCell} {
		if c := packetPaddedCapacity(bulk); c != bulk {
			t.Fatalf("bulk cell %d was padded to %d", bulk, c)
		}
	}
}
