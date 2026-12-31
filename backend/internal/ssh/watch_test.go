package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"net"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// execServer is an in-process SSH server that runs each exec request in local
// bash, so WatchUsage runs over a real SSH connection against this machine's
// Docker. Each command started sends a channel that closes when it exits.
func execServer(t *testing.T) (usecase.SSHTarget, chan chan struct{}) {
	t.Helper()
	_, hostKey, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := gossh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ServerConfig{PublicKeyCallback: func(gossh.ConnMetadata, gossh.PublicKey) (*gossh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	started := make(chan chan struct{}, 4)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := gossh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go gossh.DiscardRequests(reqs)
				for nc := range chans {
					ch, chReqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						var req *gossh.Request
						for r := range chReqs {
							if r.Type == "exec" {
								req = r
								break
							}
							_ = r.Reply(false, nil)
						}
						if req == nil {
							return
						}
						n := binary.BigEndian.Uint32(req.Payload[:4])
						cmd := exec.Command("bash", "-c", string(req.Payload[4:4+n]))
						cmd.Stdout = ch
						_ = req.Reply(true, nil)
						if err := cmd.Start(); err != nil {
							_ = ch.Close()
							return
						}
						exited := make(chan struct{})
						started <- exited
						defer close(exited)
						// The request stream ends when the client closes the
						// channel, as sshd sees it: that ends the command.
						go func() {
							for r := range chReqs {
								_ = r.Reply(false, nil)
							}
							_ = cmd.Process.Kill()
						}()
						_ = cmd.Wait()
						_ = ch.Close()
					}()
				}
			}()
		}
	}()

	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	block, err := gossh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	port := addr.Port
	return usecase.SSHTarget{Host: "127.0.0.1", Port: port, User: "berth", PrivateKey: string(pem.EncodeToMemory(block)), Fingerprint: gossh.FingerprintSHA256(hostSigner.PublicKey())}, started
}

func TestWatchUsage_OverSSHUntilCancelled(t *testing.T) {
	if testing.Short() {
		t.Skip("uses docker")
	}
	if err := exec.Command("docker", "image", "inspect", "alpine:latest").Run(); err != nil {
		t.Skip("docker or alpine:latest not available")
	}
	dep := "berth-sshwatch-" + strings.ReplaceAll(time.Now().Format("150405.000"), ".", "")
	out, err := exec.Command("docker", "run", "-d", "--rm", "--cpus", "0.5", "--label", "mountabo.deployment="+dep, "alpine:latest", "sh", "-c", "while :; do :; done").Output()
	if err != nil {
		t.Fatalf("docker run: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })

	target, started := execServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	var (
		mu       sync.Mutex
		readings []usecase.UsageReading
	)
	done := make(chan error, 1)
	go func() {
		done <- NewClient().WatchUsage(ctx, target, dep, func(r usecase.UsageReading) {
			mu.Lock()
			defer mu.Unlock()
			readings = append(readings, r)
			if len(readings) == 3 {
				cancel()
			}
		})
	}()

	var exited chan struct{}
	select {
	case exited = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("watch never started on the server")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WatchUsage after cancel = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("WatchUsage didn't return after cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(readings) < 3 {
		t.Fatalf("got %d readings", len(readings))
	}
	a, b := readings[0], readings[2]
	if len(a.Containers) != 1 || len(b.Containers) != 1 {
		t.Fatalf("containers = %+v / %+v", a.Containers, b.Containers)
	}
	cores := float64(b.Containers[0].CPUMicros-a.Containers[0].CPUMicros) / 1e6 / (b.Uptime - a.Uptime)
	if cores < 0.3 || cores > 0.6 {
		t.Errorf("read %.2f cores over SSH, want about 0.5", cores)
	}

	// Cancelling must also stop the loop on the server, not leave it running.
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Error("the watch loop kept running on the server after cancel")
	}
}
