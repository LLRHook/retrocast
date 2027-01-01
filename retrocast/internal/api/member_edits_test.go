package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/victorivanov/retrocast/internal/database"
	"github.com/victorivanov/retrocast/internal/gateway"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/service"
)

func TestMemberEditsRollbackWithIdentityFailure(t *testing.T) {
	_, _, pool := pilotContractServer(t)
	ctx := context.Background()
	gw := &mockGateway{}
	guilds, members, roles := database.NewGuildRepository(pool), database.NewMemberRepository(pool), database.NewRoleRepository(pool)
	perms := service.NewPermissionChecker(guilds, members, roles, database.NewChannelOverrideRepository(pool))
	broken := service.NewMemberService(failingMemberHydrator{members}, guilds, roles, gw, perms)
	nick := "Tempo"
	ids := []int64{31}
	for _, self := range []bool{true, false} {
		var err error
		if self {
			_, err = broken.UpdateSelf(ctx, 1, 200, &nick)
		} else {
			_, err = broken.UpdateMember(ctx, 1, 100, 200, &nick, &ids)
		}
		if !errors.Is(err, service.ErrInternal) {
			t.Fatalf("identity failure returned %v", err)
		}
		got, err := members.GetByGuildAndUser(ctx, 1, 200)
		if err != nil || got == nil {
			t.Fatalf("missing member after rollback: %v", err)
		}
		if got.Nickname != nil || !slices.Equal(got.Roles, []int64{30}) || len(gw.events) != 0 {
			t.Errorf("self=%t edit survived failure: nickname=%v roles=%v events=%d", self, got.Nickname != nil, got.Roles, len(gw.events))
		}
	}

	working := service.NewMemberService(members, guilds, roles, gw, perms)
	got, err := working.UpdateMember(ctx, 1, 100, 200, &nick, &ids)
	if err != nil || got == nil || got.User == nil || got.User.ID != 200 || got.Nickname == nil || *got.Nickname != nick || !slices.Equal(got.Roles, []int64{30, 31}) {
		t.Fatalf("successful retry: %+v, %v", got, err)
	}
	if len(gw.events) != 1 || gw.events[0].Event != gateway.EventGuildMemberUpdate || gw.events[0].Data != got {
		t.Fatalf("expected one update with hydrated member, got %v", gw.events)
	}
}

// Count the actual statements (including locks, BEGIN and COMMIT) for replacing
// both a single role and a large set. The default role must always survive.
func TestMemberRoleBatchBudget(t *testing.T) {
	tracer := &l40R2CountTracer{}
	_, _, pool := pilotContractServerWithTracer(t, tracer)
	ctx := context.Background()
	gw := &mockGateway{}
	guilds, members, roles := database.NewGuildRepository(pool), database.NewMemberRepository(pool), database.NewRoleRepository(pool)
	perms := service.NewPermissionChecker(guilds, members, roles, database.NewChannelOverrideRepository(pool))
	svc := service.NewMemberService(members, guilds, roles, gw, perms)
	_, err := pool.Exec(ctx, `INSERT INTO roles(id,guild_id,name,position)
		SELECT i,1,'role-' || i,i FROM generate_series(100,227) AS i`)
	if err != nil {
		t.Fatal(err)
	}
	swap := func(first, count int) int {
		t.Helper()
		ids := make([]int64, count)
		for i := range ids {
			ids[i] = int64(first + i)
		}
		request := slices.Clone(ids)
		slices.Reverse(request)
		request = append(request, request[0]) // repeated IDs do not add extra writes
		tracer.take()
		got, err := svc.UpdateMember(ctx, 1, 100, 200, nil, &request)
		statements := tracer.take()
		t.Logf("swap %d roles: %d statements", count, len(statements))
		if err != nil || got == nil || !slices.Equal(got.Roles, append([]int64{30}, ids...)) {
			t.Fatalf("replace %d roles: %+v, %v", count, got, err)
		}
		return len(statements)
	}
	swap(100, 1)
	one := swap(101, 1)
	swap(100, 64)
	many := swap(164, 64)
	if many != one || many > 16 {
		t.Fatalf("replacing one role took %d statements, 64 took %d", one, many)
	}
}

func TestRepeatBanHasNoSideEffects(t *testing.T) {
	e, token, pool := pilotContractServer(t)
	ctx := context.Background()
	gw := &mockGateway{}
	guilds, members, roles := database.NewGuildRepository(pool), database.NewMemberRepository(pool), database.NewRoleRepository(pool)
	perms := service.NewPermissionChecker(guilds, members, roles, database.NewChannelOverrideRepository(pool))
	bans := database.NewBanRepository(pool)
	svc := service.NewBanService(guilds, members, roles, bans, gw, perms)
	first := "first reason"
	if err := svc.BanMember(ctx, 1, 100, 300, &first); err != nil {
		t.Fatalf("initial ban of non-member: %v", err)
	}
	if len(gw.events) != 1 || gw.events[0].Event != gateway.EventGuildBanAdd || len(gw.unsubscriptions) != 0 {
		t.Fatal("banning a non-member reported a second departure")
	}
	gw.events = nil
	if err := svc.BanMember(ctx, 1, 100, 300, nil); !errors.Is(err, service.ErrConflict) {
		t.Errorf("repeat ban returned %v", err)
	}
	if len(gw.events) != 0 || len(gw.unsubscriptions) != 0 {
		t.Error("repeat ban emitted a second event or unsubscribe")
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/guilds/1/bans/300", strings.NewReader(`{"reason":"overwrite"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"ALREADY_BANNED"`) {
		t.Fatalf("repeat ban: %d %s", rec.Code, rec.Body.String())
	}
	got, err := bans.GetByGuildAndUser(ctx, 1, 300)
	if err != nil || got == nil || got.Reason == nil || *got.Reason != first {
		t.Fatalf("original ban changed: %+v %v", got, err)
	}
}

func TestMemberDisappearsBeforeWrite(t *testing.T) {
	members := &mockMemberRepo{
		GetByGuildAndUserFn: func(context.Context, int64, int64) (*models.Member, error) {
			return &models.Member{GuildID: 1, UserID: 200}, nil
		},
		DeleteFn: func(context.Context, int64, int64) error { return pgx.ErrNoRows },
		UpdateFn: func(context.Context, *models.Member) error { return pgx.ErrNoRows },
	}
	guilds := &mockGuildRepo{GetByIDFn: func(context.Context, int64) (*models.Guild, error) {
		return &models.Guild{ID: 1, OwnerID: 100}, nil
	}}
	gw := &mockGateway{}
	svc := service.NewMemberService(members, guilds, nil, gw, nil)
	ctx := context.Background()
	nick := "Tempo"
	if _, err := svc.UpdateSelf(ctx, 1, 200, &nick); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("update after removal returned %v", err)
	}
	if err := svc.LeaveGuild(ctx, 1, 200); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("leave after removal returned %v", err)
	}
	if len(gw.events) != 0 || len(gw.unsubscriptions) != 0 {
		t.Fatal("missing member emitted a stale event or unsubscribe")
	}
}

func TestMemberLeaveRacingBan(t *testing.T) {
	_, _, pool := pilotContractServer(t)
	ctx := context.Background()
	gw := &mockGateway{}
	guilds, members, roles := database.NewGuildRepository(pool), database.NewMemberRepository(pool), database.NewRoleRepository(pool)
	perms := service.NewPermissionChecker(guilds, members, roles, database.NewChannelOverrideRepository(pool))
	bans := service.NewBanService(guilds, members, roles, database.NewBanRepository(pool), gw, perms)
	svc := service.NewMemberService(members, guilds, roles, gw, perms)
	start := make(chan struct{})
	left, banned := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		left <- svc.LeaveGuild(ctx, 1, 200)
	}()
	go func() {
		<-start
		banned <- bans.BanMember(ctx, 1, 100, 200, nil)
	}()
	close(start)
	leaveErr, banErr := <-left, <-banned
	if banErr != nil || (leaveErr != nil && !errors.Is(leaveErr, service.ErrNotFound)) {
		t.Fatalf("leave: %v, ban: %v", leaveErr, banErr)
	}
	counts := map[string]int{}
	for _, event := range gw.events {
		counts[event.Event]++
	}
	if counts[gateway.EventGuildBanAdd] != 1 || counts[gateway.EventGuildMemberRemove] != 1 || len(gw.unsubscriptions) != 1 {
		t.Fatalf("events: %v, unsubscribed: %v", counts, gw.unsubscriptions)
	}
}
