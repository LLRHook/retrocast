package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/victorivanov/retrocast/internal/gateway"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/permissions"
	"github.com/victorivanov/retrocast/internal/service"
	"testing"
)

func TestGatewayPermissionErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		hidden bool
	}{
		{"allowed", nil, false}, {"forbidden", service.Forbidden("FORBIDDEN", "hidden"), true}, {"not-found", service.NotFound("NOT_FOUND", "missing"), true}, {"wrapped-forbidden", fmt.Errorf("wrapped: %w", service.ErrForbidden), true}, {"internal", service.Internal("INTERNAL", "lookup failed"), false}, {"deadline", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := gatewayPermissionResult(tc.err)
			if errors.Is(got, gateway.ErrChannelHidden) != tc.hidden {
				t.Fatal("wrong definitive classification")
			}
			if !tc.hidden && got != tc.err {
				t.Fatal("infrastructure error not preserved")
			}
		})
	}
}

type stubChannelRepo struct {
	ch *models.Channel
}

func (s *stubChannelRepo) Create(context.Context, *models.Channel) error           { return nil }
func (s *stubChannelRepo) GetByID(context.Context, int64) (*models.Channel, error) { return s.ch, nil }
func (s *stubChannelRepo) GetByGuildID(context.Context, int64) ([]models.Channel, error) {
	return nil, nil
}
func (s *stubChannelRepo) Update(context.Context, *models.Channel) error { return nil }
func (s *stubChannelRepo) Delete(context.Context, int64) error           { return nil }

type stubGuildRepo struct{ guild *models.Guild }

func (s *stubGuildRepo) Create(context.Context, *models.Guild) error           { return nil }
func (s *stubGuildRepo) GetByID(context.Context, int64) (*models.Guild, error) { return s.guild, nil }
func (s *stubGuildRepo) Update(context.Context, *models.Guild) error           { return nil }
func (s *stubGuildRepo) Delete(context.Context, int64) error                   { return nil }
func (s *stubGuildRepo) GetByUserID(context.Context, int64) ([]models.Guild, error) {
	return nil, nil
}

type stubMemberRepo struct{ member *models.Member }

func (s *stubMemberRepo) HydrateUsers(context.Context, []*models.Member) error { return nil }
func (s *stubMemberRepo) Create(context.Context, *models.Member) error         { return nil }
func (s *stubMemberRepo) GetByGuildAndUser(context.Context, int64, int64) (*models.Member, error) {
	return s.member, nil
}
func (s *stubMemberRepo) CountByGuildID(context.Context, int64) (int, error) { return 0, nil }
func (s *stubMemberRepo) GetByGuildID(context.Context, int64, int, int) ([]models.Member, error) {
	return nil, nil
}
func (s *stubMemberRepo) Update(context.Context, *models.Member) error       { return nil }
func (s *stubMemberRepo) Delete(context.Context, int64, int64) error         { return nil }
func (s *stubMemberRepo) AddRole(context.Context, int64, int64, int64) error { return nil }
func (s *stubMemberRepo) RemoveRole(context.Context, int64, int64, int64) error {
	return nil
}

func (s *stubMemberRepo) ApplyRoleChanges(context.Context, int64, int64, []int64, []int64) error {
	return nil
}

type stubRoleRepo struct{ roles []models.Role }

func (s *stubRoleRepo) Create(context.Context, *models.Role) error           { return nil }
func (s *stubRoleRepo) GetByID(context.Context, int64) (*models.Role, error) { return nil, nil }
func (s *stubRoleRepo) GetByGuildID(context.Context, int64) ([]models.Role, error) {
	return s.roles, nil
}
func (s *stubRoleRepo) Update(context.Context, *models.Role) error { return nil }
func (s *stubRoleRepo) Delete(context.Context, int64) error        { return nil }
func (s *stubRoleRepo) GetByMember(context.Context, int64, int64) ([]models.Role, error) {
	return nil, nil
}

type stubOverrideRepo struct{ overrides []models.ChannelOverride }

func (s *stubOverrideRepo) Set(context.Context, *models.ChannelOverride) error { return nil }
func (s *stubOverrideRepo) GetByChannel(context.Context, int64) ([]models.ChannelOverride, error) {
	return s.overrides, nil
}
func (s *stubOverrideRepo) Delete(context.Context, int64, int64) error { return nil }

// Review finding #1: deleting a private channel cascade-deletes channel overrides.
// With SetChannelRepository wired as in main.go, a missing channel must return
// ErrNotFound -> gateway.ErrChannelHidden instead of falling back to @everyone perms.
func TestDeletedPrivateChannelFailsClosedInGatewayPermissionCheck(t *testing.T) {
	channels := &stubChannelRepo{ch: &models.Channel{ID: 50, GuildID: 1}}
	guilds := &stubGuildRepo{guild: &models.Guild{ID: 1, OwnerID: 999}}
	members := &stubMemberRepo{member: &models.Member{GuildID: 1, UserID: 100}}
	roles := &stubRoleRepo{roles: []models.Role{
		{ID: 10, GuildID: 1, Name: "@everyone", Permissions: int64(permissions.PermViewChannel), IsDefault: true},
	}}
	overrides := &stubOverrideRepo{overrides: []models.ChannelOverride{
		{ChannelID: 50, RoleID: 10, Deny: int64(permissions.PermViewChannel)},
	}}

	pc := newPermissionChecker(guilds, members, roles, overrides, channels)
	gwChecker := newGatewayPermissionChecker(pc)

	// While channel exists with deny override: hidden.
	err := gwChecker.RequireChannelPermission(context.Background(), 1, 50, 100, permissions.PermViewChannel)
	if !errors.Is(err, gateway.ErrChannelHidden) {
		t.Fatalf("existing private channel: got %v, want ErrChannelHidden", err)
	}

	// Simulate channel deletion + CASCADE delete of channel_overrides.
	channels.ch = nil
	overrides.overrides = nil

	err = gwChecker.RequireChannelPermission(context.Background(), 1, 50, 100, permissions.PermViewChannel)
	if !errors.Is(err, gateway.ErrChannelHidden) {
		t.Fatalf("deleted private channel must fail closed with ErrChannelHidden, got %v", err)
	}
}
