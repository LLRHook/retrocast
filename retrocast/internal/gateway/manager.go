package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/victorivanov/retrocast/internal/auth"
	"github.com/victorivanov/retrocast/internal/database"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/permissions"
	"github.com/victorivanov/retrocast/internal/redis"
)

const (
	replayBufferSize = 100
	// A single guild leaves two slots for others. Multiple guilds can fill the pool.
	maxPerGuildVisibilityLookups = 4
	maxGlobalVisibilityLookups   = 6
	maxVisibilityResolveAttempts = 4
	defaultPresenceGrace         = 10 * time.Second
)

// ErrChannelHidden denotes a definitive forbidden or not-found permission result.
var ErrChannelHidden = errors.New("channel hidden")

// PermissionCheckerFunc adapts the REST resolver without importing service.
type PermissionCheckerFunc func(context.Context, int64, int64, int64, permissions.Permission) error

func (f PermissionCheckerFunc) RequireChannelPermission(ctx context.Context, guildID, channelID, userID int64, p permissions.Permission) error {
	return f(ctx, guildID, channelID, userID, p)
}

type visLookupKey struct {
	guildID   int64
	channelID int64
	userID    int64
	epoch     uint64
}

type visLookupCall struct {
	done    chan struct{}
	visible bool
	err     error
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

type keyedMutex struct {
	mu    sync.Mutex
	locks map[int64]*keyedLock
}

func newKeyedMutex() keyedMutex {
	return keyedMutex{locks: make(map[int64]*keyedLock)}
}

func (k *keyedMutex) lock(id int64) func() {
	k.mu.Lock()
	entry := k.locks[id]
	if entry == nil {
		entry = &keyedLock{}
		k.locks[id] = entry
	}
	entry.refs++
	k.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 && k.locks[id] == entry {
			delete(k.locks, id)
		}
		k.mu.Unlock()
	}
}

type preparedDispatch struct {
	event     string
	eventJSON []byte
	raw       json.RawMessage
}

var preEncodedEvents = map[string][]byte{
	EventReady:                 []byte(`"READY"`),
	EventMessageCreate:         []byte(`"MESSAGE_CREATE"`),
	EventMessageUpdate:         []byte(`"MESSAGE_UPDATE"`),
	EventMessageDelete:         []byte(`"MESSAGE_DELETE"`),
	EventGuildCreate:           []byte(`"GUILD_CREATE"`),
	EventGuildUpdate:           []byte(`"GUILD_UPDATE"`),
	EventGuildDelete:           []byte(`"GUILD_DELETE"`),
	EventChannelCreate:         []byte(`"CHANNEL_CREATE"`),
	EventChannelUpdate:         []byte(`"CHANNEL_UPDATE"`),
	EventChannelDelete:         []byte(`"CHANNEL_DELETE"`),
	EventGuildMemberAdd:        []byte(`"GUILD_MEMBER_ADD"`),
	EventGuildMemberRemove:     []byte(`"GUILD_MEMBER_REMOVE"`),
	EventGuildMemberUpdate:     []byte(`"GUILD_MEMBER_UPDATE"`),
	EventGuildRoleCreate:       []byte(`"GUILD_ROLE_CREATE"`),
	EventGuildRoleUpdate:       []byte(`"GUILD_ROLE_UPDATE"`),
	EventGuildRoleDelete:       []byte(`"GUILD_ROLE_DELETE"`),
	EventTypingStart:           []byte(`"TYPING_START"`),
	EventPresenceUpdate:        []byte(`"PRESENCE_UPDATE"`),
	EventVoiceStateUpdate:      []byte(`"VOICE_STATE_UPDATE"`),
	EventGuildBanAdd:           []byte(`"GUILD_BAN_ADD"`),
	EventGuildBanRemove:        []byte(`"GUILD_BAN_REMOVE"`),
	EventMessageReactionAdd:    []byte(`"MESSAGE_REACTION_ADD"`),
	EventMessageReactionRemove: []byte(`"MESSAGE_REACTION_REMOVE"`),
}

func prepareDispatch(event string, data any) (preparedDispatch, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return preparedDispatch{}, err
	}
	eventJSON, ok := preEncodedEvents[event]
	if !ok {
		eventJSON, err = json.Marshal(event)
		if err != nil {
			return preparedDispatch{}, err
		}
	}
	return preparedDispatch{
		event:     event,
		eventJSON: eventJSON,
		raw:       raw,
	}, nil
}

func (d *preparedDispatch) frame(seq int64) []byte {
	var seqBuf [20]byte
	seqBytes := strconv.AppendInt(seqBuf[:0], seq, 10)
	if len(d.raw) > 0 {
		buf := make([]byte, 0, len(`{"op":0,"d":`)+len(d.raw)+len(`,"s":`)+len(seqBytes)+len(`,"t":`)+len(d.eventJSON)+1)
		buf = append(buf, `{"op":0,"d":`...)
		buf = append(buf, d.raw...)
		buf = append(buf, `,"s":`...)
		buf = append(buf, seqBytes...)
		buf = append(buf, `,"t":`...)
		buf = append(buf, d.eventJSON...)
		buf = append(buf, '}')
		return buf
	}
	buf := make([]byte, 0, len(`{"op":0,"s":`)+len(seqBytes)+len(`,"t":`)+len(d.eventJSON)+1)
	buf = append(buf, `{"op":0,"s":`...)
	buf = append(buf, seqBytes...)
	buf = append(buf, `,"t":`...)
	buf = append(buf, d.eventJSON...)
	buf = append(buf, '}')
	return buf
}

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return nil
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(v)
		}
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err == nil {
		*f = flexInt64(v)
	}
	return nil
}

func extractChannelID(event string, data any, raw json.RawMessage) int64 {
	if event == EventChannelUpdate {
		switch v := data.(type) {
		case *models.Channel:
			if v != nil {
				return v.ID
			}
			return 0
		case models.Channel:
			return v.ID
		}
		if len(raw) == 0 || raw[0] != '{' {
			return 0
		}
		var probe struct {
			ID flexInt64 `json:"id"`
		}
		_ = json.Unmarshal(raw, &probe)
		return int64(probe.ID)
	}

	switch v := data.(type) {
	case *models.MessageWithAuthor:
		if v != nil {
			return v.ChannelID
		}
		return 0
	case models.MessageWithAuthor:
		return v.ChannelID
	case *models.Message:
		if v != nil {
			return v.ChannelID
		}
		return 0
	case models.Message:
		return v.ChannelID
	case TypingStartData:
		return v.ChannelID
	case *TypingStartData:
		if v != nil {
			return v.ChannelID
		}
		return 0
	case *models.VoiceState:
		if v != nil {
			return v.ChannelID
		}
		return 0
	case models.VoiceState:
		return v.ChannelID
	case PresenceUpdateData, *PresenceUpdateData, *models.Channel, models.Channel, *models.Guild, models.Guild, *models.Member, models.Member, *models.Ban, models.Ban:
		return 0
	}
	if len(raw) == 0 || raw[0] != '{' {
		return 0
	}
	var probe struct {
		ChannelID flexInt64 `json:"channel_id"`
	}
	_ = json.Unmarshal(raw, &probe)
	return int64(probe.ChannelID)
}

// Manager manages all active WebSocket connections and event routing.
type Manager struct {
	allowedOrigins string
	presenceGrace  time.Duration
	mu             sync.RWMutex
	guildDispatch  keyedMutex
	lookupSem      chan struct{}
	offlineEpoch   map[int64]uint64
	// Acquire before mu, never under guildDispatch. Orders Redis writes, session
	// state and broadcasts for one user without blocking other users on I/O.
	presenceWrites     keyedMutex
	membershipEpoch    map[int64]uint64
	permEpoch          map[int64]uint64
	permissionFailures atomic.Uint64
	connections        map[int64]map[*Connection]bool // userID → active connections
	subscriptions      map[int64]map[int64]bool       // guildID → set of active userIDs
	sessions           map[string]*Connection         // sessionID → active or resumable connection
	userSessions       map[int64]map[*Connection]bool // userID → all sessions (active + resumable)
	guildSessions      map[int64]map[*Connection]bool // guildID → all subscribed sessions (active + resumable)
	disconnected       map[*Connection]struct{}       // sessions awaiting resume or expiry

	visibility map[int64]map[[2]int64]bool // guildID → {channelID, userID} → visible
	inflight   map[visLookupKey]*visLookupCall
	checker    interface {
		RequireChannelPermission(context.Context, int64, int64, int64, permissions.Permission) error
	}

	tokens     *auth.TokenService
	guilds     database.GuildRepository
	readStates database.ReadStateRepository
	redis      *redis.Client
}

// NewManager creates a new gateway Manager.
func NewManager(
	tokens *auth.TokenService,
	guilds database.GuildRepository,
	readStates database.ReadStateRepository,
	redisClient *redis.Client,
) *Manager {
	return &Manager{
		presenceGrace:   defaultPresenceGrace,
		guildDispatch:   newKeyedMutex(),
		lookupSem:       make(chan struct{}, maxGlobalVisibilityLookups),
		connections:     make(map[int64]map[*Connection]bool),
		subscriptions:   make(map[int64]map[int64]bool),
		sessions:        make(map[string]*Connection),
		userSessions:    make(map[int64]map[*Connection]bool),
		guildSessions:   make(map[int64]map[*Connection]bool),
		disconnected:    make(map[*Connection]struct{}),
		visibility:      make(map[int64]map[[2]int64]bool),
		inflight:        make(map[visLookupKey]*visLookupCall),
		offlineEpoch:    make(map[int64]uint64),
		presenceWrites:  newKeyedMutex(),
		membershipEpoch: make(map[int64]uint64),
		permEpoch:       make(map[int64]uint64),
		tokens:          tokens,
		guilds:          guilds,
		readStates:      readStates,
		redis:           redisClient,
	}
}

func (m *Manager) SetPermissionChecker(p interface {
	RequireChannelPermission(context.Context, int64, int64, int64, permissions.Permission) error
}) {
	m.mu.Lock()
	m.checker = p
	m.mu.Unlock()
}

func (m *Manager) register(c *Connection) { m.mu.Lock(); defer m.mu.Unlock(); m.registerLocked(c) }
func (m *Manager) registerLocked(c *Connection) {
	m.pruneLocked()
	if prev, ok := m.sessions[c.SessionID]; ok && prev != c {
		m.removeSessionLocked(prev)
	}
	if m.connections[c.UserID] == nil {
		m.connections[c.UserID] = make(map[*Connection]bool)
	}
	m.offlineEpoch[c.UserID]++
	m.connections[c.UserID][c] = true
	m.sessions[c.SessionID] = c
	c.expires = time.Time{}
	delete(m.disconnected, c)
	if c.guildIDs == nil {
		c.guildIDs = make(map[int64]bool)
	}
	m.indexSessionLocked(c)
}

func (m *Manager) indexSessionLocked(c *Connection) {
	c.indexedUserID = c.UserID
	if m.userSessions[c.UserID] == nil {
		m.userSessions[c.UserID] = make(map[*Connection]bool)
	}
	m.userSessions[c.UserID][c] = true
	for gid := range c.guildIDs {
		if m.guildSessions[gid] == nil {
			m.guildSessions[gid] = make(map[*Connection]bool)
		}
		m.guildSessions[gid][c] = true
	}
}

func (m *Manager) removeSessionLocked(c *Connection) {
	if m.sessions[c.SessionID] == c {
		delete(m.sessions, c.SessionID)
	}
	delete(m.disconnected, c)
	uid := c.indexedUserID
	if uid == 0 {
		uid = c.UserID
	}
	if us := m.userSessions[uid]; us != nil {
		delete(us, c)
		if len(us) == 0 {
			delete(m.userSessions, uid)
		}
	}
	if c.UserID != uid {
		if us := m.userSessions[c.UserID]; us != nil {
			delete(us, c)
			if len(us) == 0 {
				delete(m.userSessions, c.UserID)
			}
		}
	}
	for gid := range c.guildIDs {
		if gs := m.guildSessions[gid]; gs != nil {
			delete(gs, c)
			if len(gs) == 0 {
				delete(m.guildSessions, gid)
			}
		}
	}
}

func (m *Manager) pruneLocked() {
	if len(m.disconnected) == 0 {
		return
	}
	now := time.Now()
	for c := range m.disconnected {
		if !c.expires.IsZero() && now.After(c.expires) {
			m.removeSessionLocked(c)
		}
	}
}

func (m *Manager) unregister(c *Connection) {
	m.mu.Lock()
	defer m.mu.Unlock()
	conns := m.connections[c.UserID]
	if !conns[c] {
		return
	}
	delete(conns, c)
	c.expires = time.Now().Add(5 * time.Minute)
	m.disconnected[c] = struct{}{}
	if len(conns) > 0 {
		return
	}
	delete(m.connections, c.UserID)
	var guilds []int64
	for id := range c.guildIDs {
		if members := m.subscriptions[id]; members[c.UserID] {
			guilds = append(guilds, id)
			delete(members, c.UserID)
			if len(members) == 0 {
				delete(m.subscriptions, id)
			}
		}
	}
	m.offlineEpoch[c.UserID]++
	grace := m.presenceGrace
	go m.clearPresenceWithGrace(c.UserID, guilds, m.offlineEpoch[c.UserID], grace)
}

func (m *Manager) clearPresenceWithGrace(userID int64, guilds []int64, epoch uint64, grace time.Duration) {
	if grace <= 0 {
		grace = defaultPresenceGrace
	}
	time.Sleep(grace)

	unlock := m.presenceWrites.lock(userID)
	defer unlock()
	m.mu.RLock()
	stillAway := len(m.connections[userID]) == 0 && m.offlineEpoch[userID] == epoch
	m.mu.RUnlock()
	if !stillAway || m.redis == nil {
		return
	}
	if err := m.storePresence(userID, "offline"); err != nil {
		return
	}

	prepared, err := prepareDispatch(EventPresenceUpdate, PresenceUpdateData{UserID: userID, Status: "offline"})
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.connections[userID]) != 0 || m.offlineEpoch[userID] != epoch {
		return
	}
	m.pruneLocked()
	for _, guildID := range guilds {
		for c := range m.guildSessions[guildID] {
			m.sendPreparedLocked(c, &prepared)
		}
	}
}

func (m *Manager) subscribeLocked(userID, guildID int64) {
	if len(m.connections[userID]) == 0 {
		return
	}
	if m.subscriptions[guildID] == nil {
		m.subscriptions[guildID] = make(map[int64]bool)
	}
	m.subscriptions[guildID][userID] = true
	if m.guildSessions[guildID] == nil {
		m.guildSessions[guildID] = make(map[*Connection]bool)
	}
	for c := range m.userSessions[userID] {
		if c.guildIDs == nil {
			c.guildIDs = make(map[int64]bool)
		}
		c.guildIDs[guildID] = true
		m.guildSessions[guildID][c] = true
	}
}

func (m *Manager) SubscribeToGuild(userID, guildID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.membershipEpoch[userID]++
	// Away devices need a new READY even when another device updates memberships.
	for c := range m.userSessions[userID] {
		if !m.connections[userID][c] {
			c.replayFloor = c.sequence.Load() + 1
		}
	}
	m.subscribeLocked(userID, guildID)
}

func (m *Manager) UnsubscribeFromGuild(userID, guildID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.membershipEpoch[userID]++
	delete(m.subscriptions[guildID], userID)
	if len(m.subscriptions[guildID]) == 0 {
		delete(m.subscriptions, guildID)
	}
	gs := m.guildSessions[guildID]
	for c := range m.userSessions[userID] {
		delete(c.guildIDs, guildID)
		if gs != nil {
			delete(gs, c)
		}
		c.replay.clear()
		c.replayFloor = max(c.replayFloor, c.sequence.Load())
		if !m.connections[userID][c] {
			c.replayFloor = c.sequence.Load() + 1
		}
	}
	if gs != nil && len(gs) == 0 {
		delete(m.guildSessions, guildID)
	}
	m.invalidateLocked(guildID)
}

func (m *Manager) InvalidateGuildPermissions(guildID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invalidateLocked(guildID)
}

func (m *Manager) invalidateLocked(guildID int64) {
	m.permEpoch[guildID]++
	delete(m.visibility, guildID)
	for c := range m.guildSessions[guildID] {
		c.replay.clear()
		c.replayFloor = max(c.replayFloor, c.sequence.Load())
	}
}

func (m *Manager) sendLocked(c *Connection, event string, data any) {
	prepared, err := prepareDispatch(event, data)
	if err != nil {
		return
	}
	m.sendPreparedLocked(c, &prepared)
}

func (m *Manager) sendPreparedLocked(c *Connection, prepared *preparedDispatch) {
	if c.replayFloor > c.sequence.Load() {
		return
	}
	seq := c.NextSequence()
	if evictedSeq, evicted := c.replay.push(seq, prepared.event, prepared.raw); evicted {
		c.replayFloor = max(c.replayFloor, evictedSeq)
	}
	if m.connections[c.UserID][c] {
		c.sendBytes(prepared.frame(seq))
	}
}

func (m *Manager) forceResyncLocked(c *Connection, guildID, channelID int64, err error) {
	m.permissionFailures.Add(1)
	slog.Error("gateway permission lookup failed; resynchronizing session", "guild_id", guildID, "channel_id", channelID, "user_id", c.UserID, "error", err)
	c.replay.clear()
	c.replayFloor = c.sequence.Load() + 1
	c.Close()
}

func (m *Manager) postGuildDispatchLocked(guildID int64, event string) {
	if event == EventChannelDelete {
		m.invalidateLocked(guildID)
	}
	if event == EventGuildDelete {
		delete(m.subscriptions, guildID)
		m.invalidateLocked(guildID)
		for c := range m.guildSessions[guildID] {
			delete(c.guildIDs, guildID)
		}
		delete(m.guildSessions, guildID)
	}
}

func (m *Manager) runVisibilityLookup(
	checker interface {
		RequireChannelPermission(context.Context, int64, int64, int64, permissions.Permission) error
	},
	key visLookupKey,
	call *visLookupCall,
) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("gateway permission checker panicked; failing closed", "guild_id", key.guildID, "channel_id", key.channelID, "user_id", key.userID, "panic", r)
			call.visible = false
			call.err = errors.New("permission checker panic")
			m.mu.Lock()
			delete(m.inflight, key)
			m.mu.Unlock()
			close(call.done)
		}
	}()
	if m.lookupSem != nil {
		m.lookupSem <- struct{}{}
		defer func() { <-m.lookupSem }()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := checker.RequireChannelPermission(ctx, key.guildID, key.channelID, key.userID, permissions.PermViewChannel)

	definitive := err == nil || errors.Is(err, ErrChannelHidden)
	call.visible = err == nil
	call.err = err

	m.mu.Lock()
	if definitive && m.permEpoch[key.guildID] == key.epoch {
		guildVis := m.visibility[key.guildID]
		if guildVis == nil {
			guildVis = make(map[[2]int64]bool)
			m.visibility[key.guildID] = guildVis
		}
		guildVis[[2]int64{key.channelID, key.userID}] = call.visible
	}
	delete(m.inflight, key)
	m.mu.Unlock()
	close(call.done)
}

func (m *Manager) DispatchToUser(userID int64, event string, data interface{}) {
	prepared, err := prepareDispatch(event, data)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	for c := range m.userSessions[userID] {
		m.sendPreparedLocked(c, &prepared)
	}
}

func (m *Manager) DispatchToGuild(guildID int64, event string, data interface{}) {
	m.DispatchToGuildExcept(guildID, 0, event, data)
}

func (m *Manager) DispatchToGuildExcept(guildID, exceptUserID int64, event string, data interface{}) {
	prepared, err := prepareDispatch(event, data)
	if err != nil {
		return
	}
	channelID := extractChannelID(event, data, prepared.raw)

	// Serialize dispatches per guild so same-guild event order (e.g. voice join
	// then leave, sequential channel edits, message create before channel delete)
	// is preserved even while permission lookups run without holding Manager.mu.
	unlockGuild := m.guildDispatch.lock(guildID)
	defer unlockGuild()

	m.mu.Lock()
	m.pruneLocked()
	switch event {
	case EventGuildRoleCreate, EventGuildRoleUpdate, EventGuildRoleDelete,
		EventGuildMemberUpdate, EventGuildMemberAdd, EventGuildMemberRemove,
		EventChannelCreate, EventChannelUpdate:
		m.invalidateLocked(guildID)
	}

	if channelID == 0 || m.checker == nil {
		for c := range m.guildSessions[guildID] {
			if c.UserID == exceptUserID {
				continue
			}
			m.sendPreparedLocked(c, &prepared)
		}
		m.postGuildDispatchLocked(guildID, event)
		m.mu.Unlock()
		return
	}

	var failedUsers map[int64]error
	for attempt := 0; attempt < maxVisibilityResolveAttempts; attempt++ {
		sessions := m.guildSessions[guildID]
		if len(sessions) == 0 {
			m.postGuildDispatchLocked(guildID, event)
			m.mu.Unlock()
			return
		}

		epoch := m.permEpoch[guildID]
		guildVis := m.visibility[guildID]

		type pendingCall struct {
			key   visLookupKey
			call  *visLookupCall
			owned bool
		}
		var pending []pendingCall
		var seenMissing map[int64]bool

		for c := range sessions {
			if c.UserID == exceptUserID || c.replayFloor > c.sequence.Load() {
				continue
			}
			if _, failed := failedUsers[c.UserID]; failed {
				continue
			}
			if _, ok := guildVis[[2]int64{channelID, c.UserID}]; ok {
				continue
			}
			if seenMissing[c.UserID] {
				continue
			}
			if seenMissing == nil {
				seenMissing = make(map[int64]bool)
			}
			seenMissing[c.UserID] = true

			key := visLookupKey{guildID: guildID, channelID: channelID, userID: c.UserID, epoch: epoch}
			if existing, ok := m.inflight[key]; ok {
				pending = append(pending, pendingCall{key: key, call: existing, owned: false})
			} else {
				call := &visLookupCall{done: make(chan struct{})}
				m.inflight[key] = call
				pending = append(pending, pendingCall{key: key, call: call, owned: true})
			}
		}

		if len(pending) == 0 {
			for c := range sessions {
				if c.UserID == exceptUserID || c.replayFloor > c.sequence.Load() {
					continue
				}
				if lookupErr, failed := failedUsers[c.UserID]; failed {
					m.forceResyncLocked(c, guildID, channelID, lookupErr)
					continue
				}
				if !guildVis[[2]int64{channelID, c.UserID}] {
					continue
				}
				m.sendPreparedLocked(c, &prepared)
			}
			m.postGuildDispatchLocked(guildID, event)
			m.mu.Unlock()
			return
		}

		checker := m.checker
		m.mu.Unlock()

		var ownedCalls []pendingCall
		for _, p := range pending {
			if p.owned {
				ownedCalls = append(ownedCalls, p)
			}
		}
		if len(ownedCalls) == 1 {
			m.runVisibilityLookup(checker, ownedCalls[0].key, ownedCalls[0].call)
		} else if len(ownedCalls) > 1 {
			workers := min(len(ownedCalls), maxPerGuildVisibilityLookups)
			jobs := make(chan pendingCall, len(ownedCalls))
			for _, p := range ownedCalls {
				jobs <- p
			}
			close(jobs)
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer wg.Done()
					for p := range jobs {
						m.runVisibilityLookup(checker, p.key, p.call)
					}
				}()
			}
			wg.Wait()
		}

		for _, p := range pending {
			if !p.owned {
				<-p.call.done
			}
		}

		m.mu.Lock()
		m.pruneLocked()
		if m.permEpoch[guildID] == epoch {
			for _, p := range pending {
				if p.call.err != nil && !errors.Is(p.call.err, ErrChannelHidden) {
					if failedUsers == nil {
						failedUsers = make(map[int64]error)
					}
					failedUsers[p.key.userID] = p.call.err
				}
			}
		}
	}

	// Exhausted retries under sustained permission churn: fail closed on any
	// still-unresolved session to prevent leaks or silent sequence gaps.
	guildVis := m.visibility[guildID]
	for c := range m.guildSessions[guildID] {
		if c.UserID == exceptUserID || c.replayFloor > c.sequence.Load() {
			continue
		}
		if lookupErr, failed := failedUsers[c.UserID]; failed {
			m.forceResyncLocked(c, guildID, channelID, lookupErr)
			continue
		}
		visible, ok := guildVis[[2]int64{channelID, c.UserID}]
		if !ok {
			m.forceResyncLocked(c, guildID, channelID, errors.New("permission epoch churn"))
			continue
		}
		if visible {
			m.sendPreparedLocked(c, &prepared)
		}
	}
	m.postGuildDispatchLocked(guildID, event)
	m.mu.Unlock()
}

func (m *Manager) sendToGuildInternal(guildID int64, event Event) {
	m.DispatchToGuild(guildID, event.Name, event.Data)
}

// handleIdentify processes an IDENTIFY payload from a client.
func (m *Manager) handleIdentify(c *Connection, data json.RawMessage) {
	var identify IdentifyData
	if err := json.Unmarshal(data, &identify); err != nil {
		slog.Error("invalid identify data", "error", err)
		c.Close()
		return
	}

	claims, err := m.tokens.ValidateAccessToken(identify.Token)
	if err != nil {
		slog.Warn("invalid token in identify", "error", err)
		c.Close()
		return
	}

	c.UserID = claims.UserID
	c.SessionID = uuid.NewString()
	c.presenceStatus = "online"

	// Get user's guilds and subscribe.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Fetch read states for READY payload.
	var readStates []models.ReadState
	if m.readStates != nil {
		rs, err := m.readStates.GetByUser(ctx, c.UserID)
		if err != nil {
			slog.Error("failed to get read states", "userID", c.UserID, "error", err)
		} else {
			readStates = rs
		}
	}

	// A removal can occur after the database lookup but before registration.
	for attempt := 0; attempt < 3; attempt++ {
		m.mu.RLock()
		epoch := m.membershipEpoch[c.UserID]
		m.mu.RUnlock()
		guilds, err := m.guilds.GetByUserID(ctx, c.UserID)
		if err != nil {
			c.Close()
			return
		}
		guildIDs := make([]int64, len(guilds))
		for i, g := range guilds {
			guildIDs[i] = g.ID
		}
		snapshot := m.presenceSnapshot(guildIDs, c.UserID)
		preparedReady, prepErr := prepareDispatch(EventReady, ReadyData{SessionID: c.SessionID, UserID: c.UserID, Guilds: guildIDs, ReadStates: readStates, Presences: snapshot})

		// Database and snapshot I/O run outside both locks. A grace
		// write already in progress must finish before registration goes live.
		unlock := m.presenceWrites.lock(c.UserID)
		m.mu.Lock()
		if m.membershipEpoch[c.UserID] != epoch {
			m.mu.Unlock()
			unlock()
			continue
		}
		m.registerLocked(c)
		for _, id := range guildIDs {
			m.subscribeLocked(c.UserID, id)
		}
		if prepErr == nil {
			m.sendPreparedLocked(c, &preparedReady)
		}
		m.mu.Unlock()
		m.publishConnectedPresence(c.UserID, "online")
		unlock()
		return
	}
	c.Close()
}

// handleResume preserves the session sequence or issues fresh READY on any gap.
func (m *Manager) handleResume(c *Connection, data json.RawMessage) {
	var r ResumeData
	if json.Unmarshal(data, &r) != nil {
		c.Close()
		return
	}
	claims, err := m.tokens.ValidateAccessToken(r.Token)
	if err != nil {
		c.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	guilds, guildErr := m.guilds.GetByUserID(ctx, claims.UserID)
	cancel()
	if guildErr != nil {
		c.Close()
		return
	}
	unlock := m.presenceWrites.lock(claims.UserID)
	m.mu.Lock()
	m.pruneLocked()
	old := m.sessions[r.SessionID]
	if old != nil && !old.expires.IsZero() && time.Now().After(old.expires) {
		m.removeSessionLocked(old)
		old = nil
	}
	membershipChanged := false
	if old != nil {
		if len(guilds) != len(old.guildIDs) {
			membershipChanged = true
		}
		for _, g := range guilds {
			if !old.guildIDs[g.ID] {
				membershipChanged = true
			}
		}
	}
	if membershipChanged || old == nil || old.UserID != claims.UserID || r.Sequence < old.replayFloor || r.Sequence > old.sequence.Load() || m.connections[old.UserID][old] {
		m.mu.Unlock()
		unlock()
		raw, _ := json.Marshal(IdentifyData{Token: r.Token})
		m.handleIdentify(c, raw)
		return
	}
	m.removeSessionLocked(old)
	c.presenceStatus = old.presenceStatus
	c.UserID = old.UserID
	c.SessionID = old.SessionID
	c.guildIDs = old.guildIDs
	c.replay = old.replay
	c.replayFloor = old.replayFloor
	c.sequence.Store(old.sequence.Load())
	old.guildIDs = nil
	old.replay = replayRing{}
	m.registerLocked(c)
	for id := range c.guildIDs {
		m.subscribeLocked(c.UserID, id)
	}
	c.replay.eachAfter(r.Sequence, func(p GatewayPayload) {
		c.SendPayload(p)
	})
	if c.presenceStatus == "" {
		c.presenceStatus = "online"
	}
	status := c.presenceStatus
	m.mu.Unlock()
	m.publishConnectedPresence(c.UserID, status)
	unlock()
}

// The caller owns presenceWrites for this user. Start the Redis timeout only
// after waiting for prior writes, independently of the membership query.
func (m *Manager) storePresence(userID int64, status string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.redis.SetPresence(ctx, userID, status)
}

// Registration remains usable during a Redis outage. Keep the session and
// broadcast in sync even if the best-effort cache write fails.
func (m *Manager) publishConnectedPresence(userID int64, status string) {
	if m.redis != nil {
		if err := m.storePresence(userID, status); err != nil {
			slog.Error("failed to set presence", "userID", userID, "error", err)
		}
	}
	m.broadcastPresence(userID, status)
}

func (m *Manager) refreshPresence(c *Connection) {
	if c.UserID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.redis.RefreshPresence(ctx, c.UserID); err != nil {
		slog.Error("refresh presence", "error", err)
	}
}

func (m *Manager) presenceSnapshot(guildIDs []int64, identifyingID int64) []PresenceUpdateData {
	if len(guildIDs) == 0 || m.redis == nil {
		return []PresenceUpdateData{}
	}
	m.mu.RLock()
	seen := make(map[int64]struct{})
	var userIDs []int64
	for _, id := range guildIDs {
		for c := range m.guildSessions[id] {
			if _, ok := seen[c.UserID]; !ok {
				seen[c.UserID] = struct{}{}
				userIDs = append(userIDs, c.UserID)
			}
		}
	}
	m.mu.RUnlock()
	if len(userIDs) == 0 {
		return []PresenceUpdateData{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	statuses, err := m.redis.GetPresences(ctx, userIDs)
	result := make([]PresenceUpdateData, 0, len(userIDs))
	for _, uid := range userIDs {
		status := statuses[uid]
		switch {
		case uid == identifyingID:
			// An earlier session made this user part of their own snapshot.
			// Report the upcoming IDENTIFY without writing before registration.
			status = "online"
		case err != nil:
			// A failed MGET should not hide peers whose individual keys work.
			var getErr error
			status, getErr = m.redis.GetPresence(ctx, uid)
			if getErr != nil {
				continue
			}
		}
		if status != "" && status != "offline" {
			result = append(result, PresenceUpdateData{UserID: uid, Status: status})
		}
	}
	return result
}

// handlePresenceUpdate processes a client presence update.
func (m *Manager) handlePresenceUpdate(c *Connection, data json.RawMessage) {
	var update ClientPresenceUpdate
	if err := json.Unmarshal(data, &update); err != nil {
		return
	}

	switch update.Status {
	case "online", "idle", "dnd", "invisible":
		// valid
	default:
		return
	}

	status := update.Status
	if status == "invisible" {
		status = "offline"
	}
	unlock := m.presenceWrites.lock(c.UserID)
	defer unlock()
	m.mu.RLock()
	active := m.connections[c.UserID][c]
	m.mu.RUnlock()
	if !active || m.redis == nil {
		return
	}
	if err := m.storePresence(c.UserID, status); err != nil {
		slog.Error("failed to update presence", "userID", c.UserID, "error", err)
		return
	}
	// Only explicit status changes update every device. IDENTIFY and RESUME
	// retain the existing per-session semantics for other devices.
	m.mu.Lock()
	for session := range m.userSessions[c.UserID] {
		session.presenceStatus = status
	}
	m.mu.Unlock()
	m.broadcastPresence(c.UserID, status)
}

// The caller holds the user's presence lock through the broadcast.
func (m *Manager) broadcastPresence(userID int64, status string) {
	prepared, err := prepareDispatch(EventPresenceUpdate, PresenceUpdateData{
		UserID: userID,
		Status: status,
	})
	if err != nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	var guildIDs []int64
	conns := m.connections[userID]
	if len(conns) == 1 {
		for c := range conns {
			for guildID := range c.guildIDs {
				if m.subscriptions[guildID][userID] {
					guildIDs = append(guildIDs, guildID)
				}
			}
		}
	} else if len(conns) > 1 {
		seen := make(map[int64]struct{})
		for c := range conns {
			for guildID := range c.guildIDs {
				if _, ok := seen[guildID]; !ok && m.subscriptions[guildID][userID] {
					seen[guildID] = struct{}{}
					guildIDs = append(guildIDs, guildID)
				}
			}
		}
	}
	for _, guildID := range guildIDs {
		for c := range m.guildSessions[guildID] {
			m.sendPreparedLocked(c, &prepared)
		}
	}
}
