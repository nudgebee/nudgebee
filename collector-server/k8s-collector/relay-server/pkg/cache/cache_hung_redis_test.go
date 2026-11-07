package cache

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"nudgebee/relay-server/pkg/config"
)

// A cache read against a Redis that accepts connections and never answers must
// give up quickly and report a miss. go-redis's defaults held it for 5s (#43455).
func TestRedisCacheGetAgainstHungRedisMissesQuickly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()

	cfg := &config.Config{}
	cfg.Cache.Provider = "redis"
	cfg.Cache.Redis.Host = "127.0.0.1"
	cfg.Cache.Redis.Port = ln.Addr().(*net.TCPAddr).Port

	c, err := NewCache(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, ok := c.Get(context.Background(), "k")
	elapsed := time.Since(start)

	if ok {
		t.Fatal("a hung Redis must read as a miss")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Get waited %s on a hung Redis", elapsed)
	}
}
