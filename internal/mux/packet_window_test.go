package mux

import (
	"net"
	"testing"

	"github.com/incident201/naivefox-transport/internal/cell"
)

func TestPacketPeerSendsWithLargerWindowThanItBuffers(t *testing.T) {
	peer := NewPacket(nil)
	defer peer.Close()
	app, target := net.Pipe()
	defer app.Close()
	id, err := peer.Open(target, "localhost:443")
	if err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	credit, budget := peer.streams[id].credit, peer.streams[id].budget
	peer.mu.Unlock()
	if credit != cell.PacketWindow || budget != cell.HTTP3Window {
		t.Fatalf("packet windows send=%d receive=%d", credit, budget)
	}
	if err := peer.Receive([]cell.Frame{{Kind: cell.Opened, Stream: id}}); err != nil {
		t.Fatal(err)
	}
	if err := peer.Receive([]cell.Frame{{Kind: cell.Data, Stream: id, Body: make([]byte, cell.HTTP3Window+1)}}); err == nil {
		t.Fatal("receive budget exceeded the upload buffer")
	}
}

func TestPacketPeerCoalescesSmallReadsAndThresholdsCredit(t *testing.T) {
	peer := NewPacket(nil)
	defer peer.Close()
	app, target := net.Pipe()
	defer app.Close()
	id, err := peer.Open(target, "localhost:443")
	if err != nil {
		t.Fatal(err)
	}
	peer.Take(4096)
	// Write 32 small 1-KiB chunks (more than the old 16-slot channel) without draining;
	// readPacket must coalesce them into a single DATA frame without blocking.
	done := make(chan error, 1)
	go func() {
		chunk := make([]byte, 1024)
		for range 32 {
			if _, err := app.Write(chunk); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for peer.Pressure().Queued < 32*1024 {
		<-peer.Changes()
	}
	frames := peer.Take(cell.PacketMaxCell - cell.Header)
	total := 0
	for _, f := range frames {
		if f.Kind == cell.Data {
			total += len(f.Body)
		}
	}
	if total != 32*1024 || len(frames) > 2 {
		t.Fatalf("small reads did not coalesce: frames=%d bytes=%d", len(frames), total)
	}
	// Small grant below 25% of 1 MiB should not trigger standalone control wake,
	// and FIN clears any remaining grant.
	peer.mu.Lock()
	peer.streams[id].grant = 64 * 1024
	peer.mu.Unlock()
	if p := peer.Pressure(); p.Controls != 0 {
		t.Fatalf("sub-threshold grant triggered standalone control wake: %+v", p)
	}
	peer.mu.Lock()
	peer.streams[id].grant = cell.HTTP3Window / 4
	peer.mu.Unlock()
	if p := peer.Pressure(); p.Controls == 0 {
		t.Fatalf("threshold grant did not wake controls: %+v", p)
	}
	if err := peer.Receive([]cell.Frame{{Kind: cell.Fin, Stream: id}}); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	remGrant := peer.streams[id].grant
	peer.mu.Unlock()
	if remGrant != 0 {
		t.Fatalf("FIN did not clear pending credit grant: %d", remGrant)
	}
}
