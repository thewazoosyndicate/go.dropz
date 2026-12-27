package server

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// fakeManager embeds the interface: an RPC under test that reaches a method
// not faked here panics instead of passing by accident.
type fakeManager struct {
	Manager
	queueLen atomic.Int32
	onQueue  func()
}

func (f *fakeManager) SetNotifier(func()) {}
func (f *fakeManager) GetSyncQueue() []*model.SyncQueueEntry {
	queue := make([]*model.SyncQueueEntry, f.queueLen.Load())
	for i := range queue {
		queue[i] = &model.SyncQueueEntry{CameraID: "cam1", Preview: true}
	}
	if f.onQueue != nil {
		f.onQueue()
	}
	return queue
}
func (f *fakeManager) ForceSync(string) (*model.SyncQueueEntry, error) {
	return nil, model.ErrCameraNotFound
}

func startServer(t *testing.T, m *fakeManager) (*DropzServer, protocol.DropzServiceClient) {
	t.Helper()
	s := NewDropzServer(m, slog.New(slog.DiscardHandler))
	s.heartbeatInterval = 20 * time.Millisecond
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Serve(l)
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); s.Stop() })
	return s, protocol.NewDropzServiceClient(conn)
}

func watchQueue(t *testing.T, c protocol.DropzServiceClient) protocol.DropzService_WatchSyncQueueClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := c.WatchSyncQueue(ctx, &protocol.GetSyncQueueRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func nextSnapshot(t *testing.T, stream protocol.DropzService_WatchSyncQueueClient) *protocol.GetSyncQueueResponse {
	t.Helper()
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Heartbeat {
			return resp
		}
	}
}

func TestWatchSendsSnapshotUpdateAndHeartbeat(t *testing.T) {
	m := &fakeManager{}
	s, c := startServer(t, m)
	stream := watchQueue(t, c)
	if n := len(nextSnapshot(t, stream).Queue); n != 0 {
		t.Fatalf("initial queue = %d", n)
	}
	if resp, err := stream.Recv(); err != nil || !resp.Heartbeat {
		t.Fatalf("want a heartbeat, got %v %v", resp, err)
	}
	m.queueLen.Store(1)
	s.NotifyUpdate()
	if q := nextSnapshot(t, stream).Queue; len(q) != 1 || !q[0].Preview {
		t.Errorf("update = %v", q)
	}
}

// A change landing while the first snapshot is being built used to reach no
// one: the stream was registered only afterwards.
func TestWatchSeesChangeDuringFirstSnapshot(t *testing.T) {
	m := &fakeManager{}
	var once atomic.Bool
	var s *DropzServer
	ready := make(chan struct{})
	m.onQueue = func() {
		if once.CompareAndSwap(false, true) {
			<-ready
			m.queueLen.Store(1)
			s.NotifyUpdate()
			time.Sleep(updateCoalesce + 100*time.Millisecond)
		}
	}
	s, c := startServer(t, m)
	close(ready)
	stream := watchQueue(t, c)
	if n := len(nextSnapshot(t, stream).Queue); n != 0 {
		t.Fatalf("first snapshot = %d", n)
	}
	if n := len(nextSnapshot(t, stream).Queue); n != 1 {
		t.Errorf("second snapshot = %d, want the change", n)
	}
}

func TestStopEndsOpenStreams(t *testing.T) {
	s, c := startServer(t, &fakeManager{})
	stream := watchQueue(t, c)
	nextSnapshot(t, stream)
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(drainTimeout - time.Second):
		t.Fatal("an open stream held up Stop")
	}
}

func TestDomainErrorsMapToCodes(t *testing.T) {
	_, c := startServer(t, &fakeManager{})
	_, err := c.ForceSync(context.Background(), &protocol.ForceSyncRequest{CameraId: "x"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %v, want NotFound", status.Code(err))
	}
}
