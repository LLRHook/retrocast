package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/victorivanov/retrocast/internal/auth"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/permissions"
	redisclient "github.com/victorivanov/retrocast/internal/redis"
)

func TestDispatchWireParityWithStandardJSON(t *testing.T) {
	avatar := "av_123"
	cases := []struct {
		name  string
		event string
		data  any
		seq   int64
	}{
		{
			name:  "message_with_author_and_html_chars",
			event: EventMessageCreate,
			data: &models.MessageWithAuthor{
				Message: models.Message{
					ID:        9007199254740993,
					ChannelID: 9007199254740995,
					AuthorID:  9007199254740997,
					Content:   `<script>alert("hi & bye")</script> 🎉`,
					CreatedAt: time.Unix(1735689600, 123456000).UTC(),
				},
				AuthorUsername:    "alice",
				AuthorDisplayName: "Alice <Admin>",
				AuthorAvatarHash:  &avatar,
				Attachments: []models.Attachment{
					{ID: 9007199254740999, Filename: "a&b.png", ContentType: "image/png", Size: 42, URL: "https://example.test/a?x=1&y=2"},
				},
			},
			seq: 42,
		},
		{
			name:  "typing_start",
			event: EventTypingStart,
			data:  TypingStartData{ChannelID: 10, GuildID: 1, UserID: 2, Timestamp: 1735689600},
			seq:   1,
		},
		{
			name:  "presence_update",
			event: EventPresenceUpdate,
			data:  PresenceUpdateData{UserID: 9007199254740993, Status: "dnd"},
			seq:   9999999999,
		},
		{
			name:  "channel_update",
			event: EventChannelUpdate,
			data:  &models.Channel{ID: 55, GuildID: 1, Name: "general", Type: models.ChannelTypeText},
			seq:   7,
		},
		{
			name:  "nil_data",
			event: EventMessageDelete,
			data:  nil,
			seq:   0,
		},
		{
			name:  "primitive_string",
			event: EventGuildUpdate,
			data:  "hello",
			seq:   3,
		},
		{
			name:  "empty_event_name",
			event: "",
			data:  map[string]any{"channel_id": "50"},
			seq:   12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareDispatch(tc.event, tc.data)
			if err != nil {
				t.Fatalf("prepareDispatch: %v", err)
			}
			got := prepared.frame(tc.seq)

			raw, err := json.Marshal(tc.data)
			if err != nil {
				t.Fatalf("json.Marshal(data): %v", err)
			}
			seq := tc.seq
			ev := tc.event
			want, err := json.Marshal(GatewayPayload{
				Op:       OpDispatch,
				Data:     raw,
				Sequence: &seq,
				Event:    &ev,
			})
			if err != nil {
				t.Fatalf("json.Marshal(payload): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("wire mismatch:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}
}

// Proves issue #51 is resolved: a slow/blocked permission lookup in guild 1
// must never hold Manager.mu or block dispatches in guild 2, DMs, or session registration.
func TestUnlockedPermissionLookupDoesNotBlockOtherGuildsOrDMs(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	guild1Started := make(chan struct{})
	guild1Release := make(chan struct{})
	var startOnce sync.Once

	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, guildID, _, _ int64, _ permissions.Permission) error {
		if guildID == 1 {
			startOnce.Do(func() { close(guild1Started) })
			<-guild1Release
		}
		return nil
	}))

	c1 := benchConn(m, 100, "g1-u100")
	c2 := benchConn(m, 200, "g2-u200")
	cDM := benchConn(m, 300, "dm-u300")
	defer c1.Close()
	defer c2.Close()
	defer cDM.Close()

	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 2)

	// Warm guild 2 cache so guild 2 dispatches take the hot cached path.
	m.DispatchToGuild(2, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 1, ChannelID: 60}})
	drainEvents(c2)

	g1Done := make(chan struct{})
	go func() {
		defer close(g1Done)
		m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 2, ChannelID: 50, Content: "guild1"}})
	}()

	select {
	case <-guild1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("guild 1 permission lookup did not start")
	}

	// While guild 1 is deterministically blocked inside the permission checker,
	// guild 2 dispatches, DM dispatches, and new connection registration must all complete.
	otherDone := make(chan struct{})
	go func() {
		defer close(otherDone)
		for i := 0; i < 50; i++ {
			m.DispatchToGuild(2, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: int64(100 + i), ChannelID: 60}})
			m.DispatchToUser(300, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: int64(200 + i), ChannelID: 99}})
		}
		c4 := benchConn(m, 400, "new-u400")
		c4.Close()
	}()

	select {
	case <-otherDone:
	case <-time.After(2 * time.Second):
		close(guild1Release)
		<-g1Done
		t.Fatal("cross-guild/DM dispatch or registration blocked on guild 1 permission lookup")
	}

	g2Events := drainEvents(c2)
	dmEvents := drainEvents(cDM)
	if len(g2Events) != 50 || len(dmEvents) != 50 {
		close(guild1Release)
		<-g1Done
		t.Fatalf("expected 50 guild2 and 50 DM events while guild1 blocked, got %d and %d", len(g2Events), len(dmEvents))
	}

	close(guild1Release)
	<-g1Done
	g1Events := drainEvents(c1)
	if len(g1Events) != 1 {
		t.Fatalf("guild 1 expected 1 event after lookup release, got %d", len(g1Events))
	}
}

func TestConcurrentColdDispatchesReuseVisibilityAcrossDevices(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	const (
		numUsers      = 10
		devicesPerUsr = 2
		numDispatches = 10
	)

	var totalLookups atomic.Int64
	var activeLookups atomic.Int64
	var peakLookups atomic.Int64
	firstWaveReady := make(chan struct{})
	releaseWave := make(chan struct{})
	var waveOnce sync.Once

	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, _ int64, _ permissions.Permission) error {
		totalLookups.Add(1)
		cur := activeLookups.Add(1)
		for {
			prev := peakLookups.Load()
			if cur <= prev || peakLookups.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= 2 {
			waveOnce.Do(func() { close(firstWaveReady) })
		}
		<-releaseWave
		activeLookups.Add(-1)
		return nil
	}))

	conns := make([]*Connection, 0, numUsers*devicesPerUsr)
	for u := int64(1); u <= numUsers; u++ {
		for d := 0; d < devicesPerUsr; d++ {
			c := benchConn(m, u, fmt.Sprintf("u%d-d%d", u, d))
			defer c.Close()
			conns = append(conns, c)
		}
		m.SubscribeToGuild(u, 1)
	}

	var wg sync.WaitGroup
	for i := 0; i < numDispatches; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{
				Message: models.Message{ID: id, ChannelID: 50, Content: fmt.Sprintf("msg-%d", id)},
			})
		}(int64(i + 1))
	}

	// The first dispatch checks each user once. Later same-guild dispatches reuse the cache.
	select {
	case <-firstWaveReady:
	case <-time.After(2 * time.Second):
		close(releaseWave)
		wg.Wait()
		t.Fatal("expected bounded parallel lookups to overlap")
	}
	close(releaseWave)
	wg.Wait()

	if got := totalLookups.Load(); got != numUsers {
		t.Fatalf("expected exactly %d permission lookups, got %d", numUsers, got)
	}
	t.Logf("lookups=%d peak=%d", totalLookups.Load(), peakLookups.Load())
	if peak := peakLookups.Load(); peak < 2 || peak > maxPerGuildVisibilityLookups {
		t.Fatalf("expected peak lookup concurrency in [2, %d], got %d", maxPerGuildVisibilityLookups, peak)
	}

	for idx, c := range conns {
		events := drainEvents(c)
		if len(events) != numDispatches {
			t.Fatalf("conn %d received %d events, want %d", idx, len(events), numDispatches)
		}
		seenIDs := make(map[int64]bool, numDispatches)
		for i, p := range events {
			if p.Sequence == nil || *p.Sequence != int64(i+1) {
				t.Fatalf("conn %d seq[%d] = %v, want %d", idx, i, p.Sequence, i+1)
			}
			var msg models.MessageWithAuthor
			if err := json.Unmarshal(p.Data, &msg); err != nil {
				t.Fatalf("unmarshal msg: %v", err)
			}
			if seenIDs[msg.ID] {
				t.Fatalf("conn %d duplicate message ID %d", idx, msg.ID)
			}
			seenIDs[msg.ID] = true
		}
	}
}

func TestPermissionRevocationDuringUnlockedLookupNeverLeaks(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	var allowMu sync.Mutex
	allow := map[int64]bool{100: true, 200: true}
	var user100Calls atomic.Int64
	inFirstLookup := make(chan struct{})
	releaseFirst := make(chan struct{})

	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, uid int64, _ permissions.Permission) error {
		if uid == 100 && user100Calls.Add(1) == 1 {
			// Read old allowed state before revocation, then pause.
			close(inFirstLookup)
			<-releaseFirst
			return nil // stale "allowed" result from before revocation
		}
		allowMu.Lock()
		ok := allow[uid]
		allowMu.Unlock()
		if ok {
			return nil
		}
		return ErrChannelHidden
	}))

	c100 := benchConn(m, 100, "u100")
	c200 := benchConn(m, 200, "u200")
	defer c100.Close()
	defer c200.Close()
	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 1)

	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{
			Message: models.Message{ID: 1, ChannelID: 50, Content: "secret-1"},
		})
	}()

	select {
	case <-inFirstLookup:
	case <-time.After(2 * time.Second):
		t.Fatal("user 100 lookup did not start")
	}

	// Revoke user 100's access and invalidate guild permissions while lookup #1 is in flight
	// (as RoleService.SetChannelOverride / AssignRole / RemoveRole do).
	allowMu.Lock()
	allow[100] = false
	allowMu.Unlock()
	m.InvalidateGuildPermissions(1)

	// Release stale "allowed" result; epoch fence must reject caching and retry.
	close(releaseFirst)
	<-dispatchDone

	for _, p := range drainEvents(c100) {
		if p.Event != nil && *p.Event == EventMessageCreate {
			t.Fatal("revoked user 100 received secret-1 via stale unlocked lookup")
		}
	}
	got200Msg := 0
	for _, p := range drainEvents(c200) {
		if p.Event != nil && *p.Event == EventMessageCreate {
			got200Msg++
		}
	}
	if got200Msg != 1 {
		t.Fatalf("authorized user 200 got %d messages, want 1", got200Msg)
	}

	// Subsequent message must also remain hidden from user 100 (cache not poisoned).
	m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{
		Message: models.Message{ID: 2, ChannelID: 50, Content: "secret-2"},
	})
	if len(drainEvents(c100)) != 0 {
		t.Fatal("visibility cache was poisoned with stale allowed result")
	}
	if len(drainEvents(c200)) != 1 {
		t.Fatal("authorized user 200 missed secret-2")
	}
	if user100Calls.Load() != 2 {
		t.Fatalf("expected 2 lookups for user 100 (stale + recheck), got %d", user100Calls.Load())
	}
}

func TestMembershipChangeDuringUnlockedLookup(t *testing.T) {
	t.Run("removal_during_lookup_never_delivers", func(t *testing.T) {
		m := newTestManager(t, &mockGuildRepo{})
		inLookup := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, uid int64, _ permissions.Permission) error {
			if uid == 100 {
				once.Do(func() { close(inLookup) })
				<-release
			}
			return nil
		}))

		c100 := benchConn(m, 100, "u100")
		c200 := benchConn(m, 200, "u200")
		defer c100.Close()
		defer c200.Close()
		m.SubscribeToGuild(100, 1)
		m.SubscribeToGuild(200, 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 1, ChannelID: 50}})
		}()

		<-inLookup
		m.UnsubscribeFromGuild(100, 1)
		close(release)
		<-done

		if len(drainEvents(c100)) != 0 {
			t.Fatal("removed member received message after UnsubscribeFromGuild")
		}
		if len(drainEvents(c200)) != 1 {
			t.Fatal("remaining member missed message")
		}
	})

	t.Run("join_during_lookup_still_delivers", func(t *testing.T) {
		m := newTestManager(t, &mockGuildRepo{})
		inLookup := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, uid int64, _ permissions.Permission) error {
			if uid == 100 {
				once.Do(func() { close(inLookup) })
				<-release
			}
			return nil
		}))

		c100 := benchConn(m, 100, "u100")
		c200 := benchConn(m, 200, "u200")
		defer c100.Close()
		defer c200.Close()
		m.SubscribeToGuild(100, 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 1, ChannelID: 50}})
		}()

		<-inLookup
		m.SubscribeToGuild(200, 1)
		close(release)
		<-done

		if len(drainEvents(c100)) != 1 || len(drainEvents(c200)) != 1 {
			t.Fatalf("expected both existing and newly joined member to receive event")
		}
	})
}

func TestSustainedEpochChurnFailsClosedAndForcesResync(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})
	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, guildID, _, _ int64, _ permissions.Permission) error {
		// Adversarially advance permEpoch on every single lookup attempt.
		m.InvalidateGuildPermissions(guildID)
		return nil
	}))

	c := benchConn(m, 100, "churn-u100")
	defer c.Close()
	m.SubscribeToGuild(100, 1)

	m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 1, ChannelID: 50}})

	if len(drainEvents(c)) != 0 {
		t.Fatal("unresolved session must fail closed and not receive message")
	}
	if m.permissionFailures.Load() != 1 {
		t.Fatalf("expected 1 permission failure, got %d", m.permissionFailures.Load())
	}
	if c.replayFloor <= c.sequence.Load() {
		t.Fatal("session replayFloor must force fresh READY on resume")
	}
	select {
	case <-c.done:
	default:
		t.Fatal("unresolved session must be closed for resync")
	}
}

func TestReplayRingBufferExactBoundariesAndWrapAround(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{
		GetByUserIDFn: func(context.Context, int64) ([]models.Guild, error) {
			return []models.Guild{{ID: 1}}, nil
		},
	})

	runCase := func(t *testing.T, resumeSeq int64, wantReady bool, wantStartSeq int64, wantCount int) {
		t.Helper()
		sid := fmt.Sprintf("ring-%d", resumeSeq)
		old := benchConn(m, 100, sid)
		defer old.Close()
		m.SubscribeToGuild(100, 1)
		m.unregister(old)

		for i := 1; i <= 250; i++ {
			m.DispatchToGuild(1, EventMessageCreate, fmt.Sprintf("m-%d", i))
		}
		if old.replayFloor != 150 {
			t.Fatalf("replayFloor = %d, want 150", old.replayFloor)
		}

		token, _ := m.tokens.GenerateAccessToken(100)
		resumed := newConnection(nil, m)
		defer resumed.Close()
		raw, _ := json.Marshal(ResumeData{Token: token, SessionID: sid, Sequence: resumeSeq})
		m.handleResume(resumed, raw)

		events := drainEvents(resumed)
		if wantReady {
			if len(events) == 0 || *events[0].Event != EventReady || resumed.SessionID == sid {
				t.Fatalf("seq %d: expected fresh READY, got session=%s events=%d", resumeSeq, resumed.SessionID, len(events))
			}
			m.unregister(resumed)
			return
		}
		if resumed.SessionID != sid {
			t.Fatalf("seq %d: lost session ID", resumeSeq)
		}
		// handleResume also broadcasts PRESENCE_UPDATE (seq 251) after replaying missed events.
		if len(events) != wantCount+1 {
			t.Fatalf("seq %d: received %d events, want %d replayed + 1 presence", resumeSeq, len(events), wantCount)
		}
		for i := 0; i < wantCount; i++ {
			p := events[i]
			wantSeq := wantStartSeq + int64(i)
			if p.Event == nil || *p.Event != EventMessageCreate {
				t.Fatalf("seq %d: event[%d].Event = %v, want %s", resumeSeq, i, p.Event, EventMessageCreate)
			}
			if p.Sequence == nil || *p.Sequence != wantSeq {
				t.Fatalf("seq %d: event[%d].Sequence = %v, want %d", resumeSeq, i, p.Sequence, wantSeq)
			}
			var content string
			_ = json.Unmarshal(p.Data, &content)
			if content != fmt.Sprintf("m-%d", wantSeq) {
				t.Fatalf("seq %d: event[%d].Data = %q, want m-%d", resumeSeq, i, content, wantSeq)
			}
		}
		last := events[wantCount]
		if last.Event == nil || *last.Event != EventPresenceUpdate || last.Sequence == nil || *last.Sequence != 251 {
			t.Fatalf("seq %d: trailing event = %+v, want PRESENCE_UPDATE seq 251", resumeSeq, last)
		}
		m.unregister(resumed)
	}

	t.Run("before_floor_falls_back_to_ready", func(t *testing.T) { runCase(t, 149, true, 0, 0) })
	t.Run("exact_floor_replays_full_100", func(t *testing.T) { runCase(t, 150, false, 151, 100) })
	t.Run("tail_replays_last_5", func(t *testing.T) { runCase(t, 245, false, 246, 5) })
}

func TestPresenceSnapshotUsesSingleBatchedMGET(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb, err := redisclient.NewClient("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()

	m := NewManager(auth.NewTokenService("test-secret"), &mockGuildRepo{}, nil, rdb)
	ctx := context.Background()

	for u := int64(1); u <= 20; u++ {
		c := benchConn(m, u, fmt.Sprintf("g1-%d", u))
		defer c.Close()
		m.SubscribeToGuild(u, 1)
		status := "online"
		if u%3 == 0 {
			status = "dnd"
		}
		if u == 20 {
			status = "offline"
		}
		_ = rdb.SetPresence(ctx, u, status)
	}
	// Populate an unrelated guild to verify index scoping.
	for u := int64(101); u <= 120; u++ {
		c := benchConn(m, u, fmt.Sprintf("g2-%d", u))
		defer c.Close()
		m.SubscribeToGuild(u, 2)
		_ = rdb.SetPresence(ctx, u, "online")
	}

	before := mr.Server().TotalCommands()
	snap := m.presenceSnapshot([]int64{1}, 0)
	after := mr.Server().TotalCommands()

	if len(snap) != 19 {
		t.Fatalf("expected 19 non-offline presences in guild 1, got %d", len(snap))
	}
	t.Logf("20 peers, %d Redis command(s)", after-before)
	if cmds := after - before; cmds != 1 {
		t.Fatalf("expected 1 batched MGET command for 20 users, executed %d Redis commands", cmds)
	}
}

func TestHighFrequencyConcurrentFanoutZeroDropsZeroMisdeliveries(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	// Channels 10..14 are public (all guild members allowed);
	// Channels 20..24 are private (only even userIDs allowed).
	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, channelID, userID int64, _ permissions.Permission) error {
		if channelID >= 20 && userID%2 != 0 {
			return ErrChannelHidden
		}
		return nil
	}))

	const (
		numGuilds      = 4
		usersPerGuild  = 10
		msgsPerChannel = 20
	)

	type connExpect struct {
		conn    *Connection
		guildID int64
		userID  int64
		want    int
	}
	var all []connExpect
	for g := int64(1); g <= numGuilds; g++ {
		for u := int64(1); u <= usersPerGuild; u++ {
			uid := g*100 + u
			devices := 1
			if u <= 2 {
				devices = 2 // multi-device users
			}
			for d := 0; d < devices; d++ {
				c := benchConn(m, uid, fmt.Sprintf("g%d-u%d-d%d", g, uid, d))
				defer c.Close()
				want := msgsPerChannel // public channel
				if uid%2 == 0 {
					want += msgsPerChannel // private channel
				}
				all = append(all, connExpect{conn: c, guildID: g, userID: uid, want: want})
			}
			m.SubscribeToGuild(uid, g)
		}
	}

	var wg sync.WaitGroup
	for g := int64(1); g <= numGuilds; g++ {
		g := g
		wg.Add(2)
		// Public channel sender
		go func() {
			defer wg.Done()
			for i := 0; i < msgsPerChannel; i++ {
				m.DispatchToGuild(g, EventMessageCreate, &models.MessageWithAuthor{
					Message: models.Message{ID: g*10000 + int64(i), ChannelID: 10 + g},
				})
			}
		}()
		// Private channel sender
		go func() {
			defer wg.Done()
			for i := 0; i < msgsPerChannel; i++ {
				m.DispatchToGuild(g, EventMessageCreate, &models.MessageWithAuthor{
					Message: models.Message{ID: g*10000 + 1000 + int64(i), ChannelID: 20 + g},
				})
			}
		}()
	}
	// Concurrent invalidation on guild 4 only (guilds 1..3 stay un-invalidated for exact count checks,
	// guild 4 also must deliver 100% of events without drops or leaks).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			m.InvalidateGuildPermissions(4)
		}
	}()
	wg.Wait()

	for _, ce := range all {
		events := drainEvents(ce.conn)
		if len(events) != ce.want {
			t.Fatalf("guild=%d user=%d session=%s received %d events, want %d", ce.guildID, ce.userID, ce.conn.SessionID, len(events), ce.want)
		}
		seen := make(map[int64]bool, len(events))
		for i, p := range events {
			if p.Sequence == nil || *p.Sequence != int64(i+1) {
				t.Fatalf("session=%s out-of-order seq[%d]=%v", ce.conn.SessionID, i, p.Sequence)
			}
			var msg models.MessageWithAuthor
			if err := json.Unmarshal(p.Data, &msg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if seen[msg.ID] {
				t.Fatalf("session=%s duplicate msg %d", ce.conn.SessionID, msg.ID)
			}
			seen[msg.ID] = true
			// Verify guild isolation (ID encodes guild*10000).
			if msg.ID/10000 != ce.guildID {
				t.Fatalf("cross-guild leak: session guild=%d received msg from guild=%d", ce.guildID, msg.ID/10000)
			}
			// Verify channel visibility isolation.
			if msg.ChannelID >= 20 && ce.userID%2 != 0 {
				t.Fatalf("visibility leak: denied user=%d received private channel=%d message", ce.userID, msg.ChannelID)
			}
		}
	}
}

func TestOfflinePresenceGraceDoesNotBlockAndRestoresOnReconnect(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})
	m.presenceGrace = 30 * time.Millisecond

	a := benchConn(m, 100, "grace-a")
	obs := benchConn(m, 200, "grace-obs")
	defer a.Close()
	defer obs.Close()
	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 1)
	_ = m.redis.SetPresence(context.Background(), 100, "online")

	// Unregister and immediately reconnect before grace elapses: must NOT broadcast offline.
	m.unregister(a)
	reconn := benchConn(m, 100, "grace-a2")
	defer reconn.Close()
	m.SubscribeToGuild(100, 1)
	time.Sleep(80 * time.Millisecond)
	if len(drainEvents(obs)) != 0 {
		t.Fatal("reconnected user unexpectedly broadcast offline")
	}

	// Now unregister the only remaining live connection: must broadcast offline.
	m.unregister(reconn)
	select {
	case raw := <-obs.Send:
		var p GatewayPayload
		_ = json.Unmarshal(raw, &p)
		var data PresenceUpdateData
		_ = json.Unmarshal(p.Data, &data)
		if p.Event == nil || *p.Event != EventPresenceUpdate || data.UserID != 100 || data.Status != "offline" {
			t.Fatalf("unexpected offline payload: %+v %+v", p, data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("offline presence update not broadcast after grace")
	}
}

func TestPermissionCheckerPanicFailsClosedWithoutCrashing(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})
	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, uid int64, _ permissions.Permission) error {
		if uid == 100 {
			panic("simulated checker panic")
		}
		return nil
	}))

	c100 := benchConn(m, 100, "panic-u100")
	c200 := benchConn(m, 200, "panic-u200")
	defer c100.Close()
	defer c200.Close()
	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 1)

	m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{Message: models.Message{ID: 1, ChannelID: 50}})

	if len(drainEvents(c100)) != 0 {
		t.Fatal("panicking lookup must fail closed for affected user")
	}
	if len(drainEvents(c200)) != 1 {
		t.Fatal("healthy sibling user must still receive message")
	}
	if m.permissionFailures.Load() != 1 {
		t.Fatalf("expected 1 permission failure, got %d", m.permissionFailures.Load())
	}
	select {
	case <-c100.done:
	default:
		t.Fatal("affected session must be closed for resync after checker panic")
	}
	if len(m.visibility[1]) != 1 {
		t.Fatalf("only healthy user visibility should be cached, got %d entries", len(m.visibility[1]))
	}
}

// Review finding #2: VOICE_STATE_UPDATE leave (channel_id: null) must not overtake
// an in-flight VOICE_STATE_UPDATE join (channel_id != 0) for the same guild.
func TestVoiceJoinThenLeavePreservesOrder(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})
	joinStarted := make(chan struct{})
	releaseJoin := make(chan struct{})
	var once sync.Once

	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, _ int64, _ permissions.Permission) error {
		once.Do(func() { close(joinStarted) })
		<-releaseJoin
		return nil
	}))

	obs := benchConn(m, 200, "voice-obs")
	defer obs.Close()
	m.SubscribeToGuild(200, 1)

	joinDone := make(chan struct{})
	go func() {
		defer close(joinDone)
		m.DispatchToGuild(1, EventVoiceStateUpdate, &models.VoiceState{
			GuildID: 1, ChannelID: 50, UserID: 100, SessionID: "voice-50",
		})
	}()

	<-joinStarted

	leaveDone := make(chan struct{})
	go func() {
		defer close(leaveDone)
		m.DispatchToGuild(1, EventVoiceStateUpdate, struct {
			GuildID   int64  `json:"guild_id,string"`
			ChannelID *int64 `json:"channel_id,string"`
			UserID    int64  `json:"user_id,string"`
		}{GuildID: 1, ChannelID: nil, UserID: 100})
	}()

	// Allow leave goroutine to enter guildDispatch.lock before releasing join.
	time.Sleep(15 * time.Millisecond)
	close(releaseJoin)
	<-joinDone
	<-leaveDone

	events := drainEvents(obs)
	if len(events) != 2 {
		t.Fatalf("expected 2 voice events, got %d", len(events))
	}
	var first, second struct {
		ChannelID *string `json:"channel_id"`
	}
	_ = json.Unmarshal(events[0].Data, &first)
	_ = json.Unmarshal(events[1].Data, &second)
	if first.ChannelID == nil || *first.ChannelID != "50" {
		t.Fatalf("first event must be join (channel_id=50), got %+v", first)
	}
	if second.ChannelID != nil {
		t.Fatalf("second event must be leave (channel_id=null), got %+v", second)
	}
}

// Review finding #3: sequential CHANNEL_UPDATE dispatches must arrive in submission order.
func TestChannelUpdatePreservesSubmissionOrder(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int64

	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, _ int64, _ permissions.Permission) error {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		return nil
	}))

	obs := benchConn(m, 200, "ch-obs")
	defer obs.Close()
	m.SubscribeToGuild(200, 1)

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		m.DispatchToGuild(1, EventChannelUpdate, &models.Channel{ID: 50, GuildID: 1, Name: "edit-1"})
	}()
	<-firstStarted

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		m.DispatchToGuild(1, EventChannelUpdate, &models.Channel{ID: 50, GuildID: 1, Name: "edit-2"})
	}()
	time.Sleep(15 * time.Millisecond)
	close(releaseFirst)
	<-done1
	<-done2

	events := drainEvents(obs)
	if len(events) != 2 {
		t.Fatalf("expected 2 channel updates, got %d", len(events))
	}
	var c1, c2 models.Channel
	_ = json.Unmarshal(events[0].Data, &c1)
	_ = json.Unmarshal(events[1].Data, &c2)
	if c1.Name != "edit-1" || c2.Name != "edit-2" {
		t.Fatalf("channel updates reordered: got [%q, %q], want [edit-1, edit-2]", c1.Name, c2.Name)
	}
}

// Review finding #1: CHANNEL_DELETE racing a private MESSAGE_CREATE must not
// overtake the message dispatch and must never leak the private message to a denied user.
func TestPrivateMessageChannelDeleteRaceNeverLeaks(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	var mu sync.Mutex
	channelExists := true
	inAllowedLookup := make(chan struct{})
	releaseAllowed := make(chan struct{})
	var releaseOnce sync.Once

	// Imitates PermissionChecker with SetChannelRepository:
	// - When channel exists: user 100 denied (override), user 200 allowed.
	// - When channel is deleted: missing channel fails closed with ErrChannelHidden.
	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, uid int64, _ permissions.Permission) error {
		mu.Lock()
		exists := channelExists
		mu.Unlock()
		if !exists {
			return ErrChannelHidden
		}
		if uid == 100 {
			return ErrChannelHidden
		}
		releaseOnce.Do(func() { close(inAllowedLookup) })
		<-releaseAllowed
		return nil
	}))

	denied := benchConn(m, 100, "denied-u100")
	allowed := benchConn(m, 200, "allowed-u200")
	defer denied.Close()
	defer allowed.Close()
	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 1)

	msgDone := make(chan struct{})
	go func() {
		defer close(msgDone)
		m.DispatchToGuild(1, EventMessageCreate, &models.MessageWithAuthor{
			Message: models.Message{ID: 1, ChannelID: 50, Content: "private-msg"},
		})
	}()
	<-inAllowedLookup

	// Simulate channel deletion right while the private message lookup is in flight.
	mu.Lock()
	channelExists = false
	mu.Unlock()
	delDone := make(chan struct{})
	go func() {
		defer close(delDone)
		m.DispatchToGuild(1, EventChannelDelete, map[string]any{"id": "50", "guild_id": "1"})
	}()
	time.Sleep(15 * time.Millisecond)
	close(releaseAllowed)
	<-msgDone
	<-delDone

	for _, p := range drainEvents(denied) {
		if p.Event != nil && *p.Event == EventMessageCreate {
			t.Fatal("denied user received private message during CHANNEL_DELETE race")
		}
	}
	// Verify allowed user received MESSAGE_CREATE before CHANNEL_DELETE.
	aEvents := drainEvents(allowed)
	if len(aEvents) != 2 || *aEvents[0].Event != EventMessageCreate || *aEvents[1].Event != EventChannelDelete {
		t.Fatalf("expected [MESSAGE_CREATE, CHANNEL_DELETE] for allowed user, got %+v", aEvents)
	}
}

// Pause the first matching SET, either before storage (offline) or after
// storage but before acknowledging the write (dnd). Subsequent writes pass.
func pausePresenceWrite(t *testing.T, mr *miniredis.Miniredis, status string, afterStore bool) (<-chan struct{}, func()) {
	t.Helper()
	paused, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	var held atomic.Bool
	mr.Server().SetPreHook(func(p *server.Peer, cmd string, args ...string) bool {
		if !strings.EqualFold(cmd, "SET") || len(args) < 2 || args[0] != "presence:100" || args[1] != status || !held.CompareAndSwap(false, true) {
			return false
		}
		if afterStore {
			_ = mr.Set(args[0], status)
		}
		close(paused)
		<-release
		if afterStore {
			p.WriteInline("OK")
		}
		return afterStore
	})
	return paused, resume
}

func waitPresenceStep(t *testing.T, ch <-chan struct{}, step string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for %s", step)
	}
}

// Observe actual lock contention instead of sleeping and hoping the second
// operation was scheduled. The blocked writer is always released on failure.
func waitPresenceContention(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.presenceWrites.mu.Lock()
		entry := m.presenceWrites.locks[100]
		queued := entry != nil && entry.refs == 2
		m.presenceWrites.mu.Unlock()
		if queued {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("same-user operation did not queue behind the pending Redis write")
}

func presenceFixture(t *testing.T) (*Manager, *miniredis.Miniredis, *Connection, *Connection, string) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb, err := redisclient.NewClient("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	m := NewManager(auth.NewTokenService("test-secret"), &mockGuildRepo{
		GetByUserIDFn: func(context.Context, int64) ([]models.Guild, error) {
			return []models.Guild{{ID: 1}}, nil
		},
	}, nil, rdb)
	m.presenceGrace = time.Millisecond
	old := benchConn(m, 100, "away")
	observer := benchConn(m, 200, "observer")
	m.SubscribeToGuild(100, 1)
	m.SubscribeToGuild(200, 1)
	t.Cleanup(old.Close)
	t.Cleanup(observer.Close)
	token, err := m.tokens.GenerateAccessToken(100)
	if err != nil {
		t.Fatal(err)
	}
	return m, mr, old, observer, token
}

func assertPresence(t *testing.T, mr *miniredis.Miniredis, c, observer *Connection, want string) {
	t.Helper()
	c.manager.presenceWrites.mu.Lock()
	pending := len(c.manager.presenceWrites.locks)
	c.manager.presenceWrites.mu.Unlock()
	if pending != 0 {
		t.Fatalf("presence locks after completion: %d", pending)
	}
	stored, err := mr.Get("presence:100")
	if err != nil || stored != want || c.presenceStatus != want {
		t.Fatalf("redis=%q (%v), session=%q, want %q", stored, err, c.presenceStatus, want)
	}
	events := drainEvents(observer)
	if len(events) == 0 {
		t.Fatal("missing presence broadcast")
	}
	last := events[len(events)-1]
	var update PresenceUpdateData
	if last.Event == nil || *last.Event != EventPresenceUpdate || json.Unmarshal(last.Data, &update) != nil || update.UserID != 100 || update.Status != want {
		t.Fatalf("last observer event = %s, want user 100 %q", last.Data, want)
	}
}

// A reconnect must read the newly acknowledged status, even when another
// device's DND is already stored and its Redis reply is still in flight.
func TestPresenceSerializationPreventsStaleOverwrite(t *testing.T) {
	m, mr, old, observer, token := presenceFixture(t)
	live := benchConn(m, 100, "live")
	defer live.Close()
	m.SubscribeToGuild(100, 1)
	m.unregister(old)
	paused, release := pausePresenceWrite(t, mr, "dnd", true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.handlePresenceUpdate(live, json.RawMessage(`{"status":"dnd"}`))
	}()
	waitPresenceStep(t, paused, "stored DND")
	c := newConnection(nil, m)
	defer c.Close()
	raw, _ := json.Marshal(ResumeData{Token: token, SessionID: old.SessionID})
	resumed := make(chan struct{})
	go func() {
		defer close(resumed)
		m.handleResume(c, raw)
	}()
	waitPresenceContention(t, m)
	release()
	waitPresenceStep(t, done, "DND reply")
	waitPresenceStep(t, resumed, "resume")
	if c.SessionID != old.SessionID || live.presenceStatus != "dnd" {
		t.Fatal("resume lost the old session or changed the live device's DND")
	}
	assertPresence(t, mr, c, observer, "dnd")
}

// In the reverse order, an online write from a reconnect cannot land after
// a newer DND from another device. Both sessions must retain the new status.
func TestPresenceUpdateDuringReconnect(t *testing.T) {
	m, mr, live, observer, token := presenceFixture(t)
	paused, release := pausePresenceWrite(t, mr, "online", false)
	c := newConnection(nil, m)
	defer c.Close()
	raw, _ := json.Marshal(IdentifyData{Token: token})
	connected := make(chan struct{})
	go func() {
		defer close(connected)
		m.handleIdentify(c, raw)
	}()
	waitPresenceStep(t, paused, "reconnect online write")
	updated := make(chan struct{})
	go func() {
		defer close(updated)
		m.handlePresenceUpdate(live, json.RawMessage(`{"status":"dnd"}`))
	}()
	waitPresenceContention(t, m)
	release()
	waitPresenceStep(t, connected, "identify")
	waitPresenceStep(t, updated, "status update")
	if live.presenceStatus != "dnd" {
		t.Fatalf("original device status = %q", live.presenceStatus)
	}
	assertPresence(t, mr, c, observer, "dnd")
}

func TestPresenceReconnectDuringOfflineWrite(t *testing.T) {
	for _, method := range []string{"identify", "resume"} {
		t.Run(method, func(t *testing.T) {
			m, mr, old, observer, token := presenceFixture(t)
			paused, release := pausePresenceWrite(t, mr, "offline", false)
			m.unregister(old)
			waitPresenceStep(t, paused, "offline write")
			c := newConnection(nil, m)
			defer c.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if method == "identify" {
					raw, _ := json.Marshal(IdentifyData{Token: token})
					m.handleIdentify(c, raw)
				} else {
					raw, _ := json.Marshal(ResumeData{Token: token, SessionID: old.SessionID})
					m.handleResume(c, raw)
				}
			}()
			waitPresenceContention(t, m)
			// A different user can still update and broadcast while SET is blocked.
			other := make(chan struct{})
			go func() {
				defer close(other)
				m.handlePresenceUpdate(observer, json.RawMessage(`{"status":"idle"}`))
			}()
			waitPresenceStep(t, other, "unrelated user")
			if stored, _ := mr.Get("presence:200"); stored != "idle" {
				t.Fatalf("unrelated user's status = %q", stored)
			}
			release()
			waitPresenceStep(t, done, method)
			assertPresence(t, mr, c, observer, "online")
			if method == "identify" {
				events := drainEvents(c)
				var ready ReadyData
				if len(events) == 0 || events[0].Event == nil || *events[0].Event != EventReady || json.Unmarshal(events[0].Data, &ready) != nil ||
					len(ready.Presences) != 1 || ready.Presences[0].UserID != 100 || ready.Presences[0].Status != "online" {
					t.Fatalf("unexpected READY presence snapshot: %+v", ready.Presences)
				}
			} else if c.SessionID != old.SessionID {
				t.Fatal("expected in-window resume")
			}

			m.handlePresenceUpdate(c, json.RawMessage(`{"status":"dnd"}`))
			assertPresence(t, mr, c, observer, "dnd")
			m.unregister(c)
			select {
			case <-observer.Send:
				if got, _ := mr.Get("presence:100"); got != "offline" {
					t.Fatalf("second disconnect left Redis at %q", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("second disconnect did not publish offline")
			}
		})
	}
}

// Review finding #7: global semaphore bounds concurrent permission lookups across all guilds.
func TestGlobalVisibilityLookupConcurrencyCap(t *testing.T) {
	m := newTestManager(t, &mockGuildRepo{})

	var active atomic.Int64
	var peak atomic.Int64
	m.SetPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _, _, _ int64, _ permissions.Permission) error {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		return nil
	}))

	const numGuilds = 4
	const usersPerGuild = 5
	for g := int64(1); g <= numGuilds; g++ {
		for u := int64(1); u <= usersPerGuild; u++ {
			uid := g*100 + u
			c := benchConn(m, uid, fmt.Sprintf("cap-%d", uid))
			defer c.Close()
			m.SubscribeToGuild(uid, g)
		}
	}

	var wg sync.WaitGroup
	for g := int64(1); g <= numGuilds; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.DispatchToGuild(g, EventMessageCreate, &models.MessageWithAuthor{
				Message: models.Message{ID: g, ChannelID: 50 + g},
			})
		}()
	}
	wg.Wait()

	t.Logf("global peak=%d", peak.Load())
	if p := peak.Load(); p < 2 || p > maxGlobalVisibilityLookups {
		t.Fatalf("global lookup concurrency peak = %d, want in [2, %d]", p, maxGlobalVisibilityLookups)
	}
}

func TestPresenceSnapshotFallsBackOnPartialError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb, err := redisclient.NewClient("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()
	m := NewManager(nil, &mockGuildRepo{}, nil, rdb)
	for uid := int64(1); uid <= 5; uid++ {
		c := benchConn(m, uid, fmt.Sprint(uid))
		defer c.Close()
		m.SubscribeToGuild(uid, 1)
		m.SubscribeToGuild(uid, 2)
	}
	_ = mr.Set("presence:1", "online")
	_ = mr.Set("presence:2", "dnd")
	_, _ = mr.Lpush("presence:3", "wrong-type")
	_ = mr.Set("presence:4", "offline")
	// Key 5 is absent. A wrong-type key alone would not fail MGET.
	var batches, gets atomic.Int32
	mr.Server().SetPreHook(func(p *server.Peer, cmd string, _ ...string) bool {
		switch strings.ToUpper(cmd) {
		case "MGET":
			batches.Add(1)
			p.WriteError("ERR synthetic batch failure")
			return true
		case "GET":
			gets.Add(1)
		}
		return false
	})
	snap := m.presenceSnapshot([]int64{1, 2}, 0)
	got := make(map[int64]string)
	for _, item := range snap {
		got[item.UserID] = item.Status
	}
	t.Logf("MGET=%d GET=%d healthy=%d", batches.Load(), gets.Load(), len(snap))
	if batches.Load() != 1 || gets.Load() != 5 || len(snap) != 2 || got[1] != "online" || got[2] != "dnd" {
		t.Fatalf("MGET=%d GET=%d snapshot=%+v", batches.Load(), gets.Load(), snap)
	}
}
