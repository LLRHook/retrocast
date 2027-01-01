package api

import (
	"fmt"
	"github.com/alicebob/miniredis/v2"
	redisclient "github.com/victorivanov/retrocast/internal/redis"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

func newSilentRedis(t *testing.T) *redisclient.Client {
	t.Helper()
	return newSilentRedisDB(t, 0)
}

func newSilentRedisDB(t *testing.T, db int) *redisclient.Client {
	t.Helper()
	upstreamAddr := miniredis.RunT(t).Addr()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var paused atomic.Bool
	release := make(chan struct{})
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", upstreamAddr)
			if err != nil {
				_ = client.Close()
				return
			}
			workers.Go(func() {
				defer func() { _ = client.Close(); _ = server.Close() }()
				done := make(chan struct{})
				go func() { _, _ = io.Copy(client, server); close(done) }()
				buf := make([]byte, 4096)
				for {
					n, err := client.Read(buf)
					if n > 0 {
						if paused.Load() {
							<-release
						}
						if _, e := server.Write(buf[:n]); e != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				_ = server.Close()
				<-done
			})
		}
	})
	t.Cleanup(func() { _ = listener.Close(); close(release); workers.Wait() })
	client, err := redisclient.NewClient(fmt.Sprintf("redis://%s/%d", listener.Addr(), db))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	paused.Store(true)
	return client
}
