package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"go.elara.ws/drpc/muxconn"
	"go.elara.ws/itd/internal/rpc"
	"storj.io/drpc/drpcmux"
)

type slowUpgradeServer struct {
	rpc.DRPCITDUnimplementedServer
	sentProgress chan struct{}
	unblock      chan struct{}
}

func (s *slowUpgradeServer) FirmwareUpgrade(_ *rpc.FirmwareUpgradeRequest, stream rpc.DRPCITD_FirmwareUpgradeStream) error {
	_ = stream.Send(&rpc.DFUProgress{Sent: 100, Recieved: 100, Total: 100})
	close(s.sentProgress)
	<-s.unblock
	// Simulate writing after the client has abruptly closed the Unix socket (EPIPE/ECONNRESET).
	_ = stream.Send(&rpc.DFUProgress{Sent: 100, Recieved: 100, Total: 100})
	return nil
}

func TestMuxServerExitsCleanlyOnAbruptClientClose(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "itd.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	impl := &slowUpgradeServer{
		sentProgress: make(chan struct{}),
		unblock:      make(chan struct{}),
	}
	mux := drpcmux.New()
	if err := rpc.DRPCRegisterITD(mux, impl); err != nil {
		t.Fatalf("DRPCRegisterITD: %v", err)
	}

	srv := newMuxServer(mux)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(ctx, ln)
	}()

	rawConn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial unix: %v", err)
	}
	mc, err := muxconn.New(rawConn)
	if err != nil {
		t.Fatalf("muxconn.New: %v", err)
	}

	client := rpc.NewDRPCITDClient(mc)
	stream, err := client.FirmwareUpgrade(ctx, &rpc.FirmwareUpgradeRequest{})
	if err != nil {
		t.Fatalf("FirmwareUpgrade: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv: %v", err)
	}
	<-impl.sentProgress

	// Abruptly close the client connection while the server RPC is still in progress
	// (reproducing the EPIPE/ECONNRESET yamux shutdown error that previously caused
	// go.elara.ws/drpc/muxserver.handleSession to spin at 100% CPU forever).
	_ = rawConn.Close()
	_ = mc.Close()
	close(impl.unblock)

	sessionsDone := make(chan struct{})
	go func() {
		srv.sessions.Wait()
		close(sessionsDone)
	}()

	select {
	case <-sessionsDone:
	case <-time.After(2 * time.Second):
		t.Fatal("muxServer session goroutine did not exit after abrupt client close (CPU spin regression)")
	}

	cancel()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("muxServer.Serve did not exit after context cancellation")
	}
}
