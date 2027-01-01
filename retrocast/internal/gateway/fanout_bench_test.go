package gateway

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/victorivanov/retrocast/internal/auth"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/permissions"
	redisclient "github.com/victorivanov/retrocast/internal/redis"
)

func benchConn(m *Manager, userID int64, sessionID string) *Connection {
	c := newConnection(nil, m)
	c.UserID = userID
	c.SessionID = sessionID
	m.register(c)
	return c
}

func sampleMessage(channelID, authorID int64) *models.MessageWithAuthor {
	avatar := "a1b2c3d4"
	return &models.MessageWithAuthor{
		Message: models.Message{
			ID:        900000000000000001,
			ChannelID: channelID,
			AuthorID:  authorID,
			Content:   "Hello everyone, this is a realistic chat message payload for fanout benchmarking.",
			CreatedAt: time.Unix(1735689600, 0).UTC(),
		},
		AuthorUsername:    "alice",
		AuthorDisplayName: "Alice",
		AuthorAvatarHash:  &avatar,
		Attachments: []models.Attachment{
			{
				ID:          800000000000000001,
				Filename:    "screenshot.png",
				ContentType: "image/png",
				Size:        245760,
				URL:         "https://chat.example.test/attachments/retrocast/ch/screenshot.png?X-Amz-Signature=deadbeef",
			},
		},
	}
}

func setupBenchManager(b *testing.B, guilds, usersPerGuild int) (*Manager, []*Connection) {
	b.Helper()
	m := NewManager(auth.NewTokenService("bench-secret"), &mockGuildRepo{}, nil, nil)
	m.SetPermissionChecker(PermissionCheckerFunc(func(context.Context, int64, int64, int64, permissions.Permission) error {
		return nil
	}))
	var targetConns []*Connection
	uid := int64(1)
	for g := 1; g <= guilds; g++ {
		gid := int64(g)
		for u := 0; u < usersPerGuild; u++ {
			c := benchConn(m, uid, fmt.Sprintf("s-%d-%d", g, uid))
			m.SubscribeToGuild(uid, gid)
			if g == 1 {
				targetConns = append(targetConns, c)
			}
			uid++
		}
	}
	// Warm visibility cache for guild 1, channel 50.
	msg := sampleMessage(50, 1)
	m.DispatchToGuild(1, EventMessageCreate, msg)
	for _, c := range targetConns {
		<-c.Send
	}
	return m, targetConns
}

func BenchmarkDispatchToGuild_HotFanout_20Members(b *testing.B) {
	m, targetConns := setupBenchManager(b, 1, 20)
	msg := sampleMessage(50, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.DispatchToGuild(1, EventMessageCreate, msg)
		for _, c := range targetConns {
			<-c.Send
		}
	}
}

func BenchmarkDispatchToGuild_MultiGuild_50Guilds_1000Sessions(b *testing.B) {
	m, targetConns := setupBenchManager(b, 50, 20)
	msg := sampleMessage(50, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.DispatchToGuild(1, EventMessageCreate, msg)
		for _, c := range targetConns {
			<-c.Send
		}
	}
}

func BenchmarkDispatchToUser_1000Sessions(b *testing.B) {
	m, targetConns := setupBenchManager(b, 50, 20)
	// Add a second device for user 1.
	c2 := benchConn(m, 1, "s-1-1-device2")
	devices := []*Connection{targetConns[0], c2}
	msg := sampleMessage(999, 2)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.DispatchToUser(1, EventMessageCreate, msg)
		for _, c := range devices {
			<-c.Send
		}
	}
}

func BenchmarkInvalidateGuildPermissions_50Guilds(b *testing.B) {
	m, _ := setupBenchManager(b, 50, 20)
	// Populate visibility entries across all 50 guilds x 5 channels.
	for g := int64(1); g <= 50; g++ {
		for ch := int64(1); ch <= 5; ch++ {
			m.DispatchToGuild(g, EventMessageCreate, sampleMessage(g*100+ch, 1))
		}
	}
	// Drain all channels so nothing blocks or closes.
	m.mu.RLock()
	for _, c := range m.sessions {
		drainEvents(c)
	}
	m.mu.RUnlock()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.InvalidateGuildPermissions(1)
	}
}

func BenchmarkPresenceSnapshot_20Users(b *testing.B) {
	mr := miniredis.RunT(b)
	rdb, err := redisclient.NewClient("redis://" + mr.Addr())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()

	m := NewManager(auth.NewTokenService("bench-secret"), &mockGuildRepo{}, nil, rdb)
	ctx := context.Background()
	for g := int64(1); g <= 10; g++ {
		for u := int64(1); u <= 20; u++ {
			uid := g*100 + u
			benchConn(m, uid, fmt.Sprintf("p-%d", uid))
			m.SubscribeToGuild(uid, g)
			if g == 1 {
				_ = rdb.SetPresence(ctx, uid, "online")
			}
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := m.presenceSnapshot([]int64{1}, 0)
		if len(snap) != 20 {
			b.Fatalf("expected 20 presences, got %d", len(snap))
		}
	}
}

func BenchmarkReplayOverflow_1000Events(b *testing.B) {
	m := NewManager(auth.NewTokenService("bench-secret"), &mockGuildRepo{}, nil, nil)
	c := benchConn(m, 1, "replay-bench")
	msg := sampleMessage(50, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 1000; j++ {
			m.DispatchToUser(1, EventMessageCreate, msg)
			<-c.Send
		}
	}
}
