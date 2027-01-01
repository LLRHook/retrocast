package service

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/victorivanov/retrocast/internal/database"
	"github.com/victorivanov/retrocast/internal/gateway"
	"github.com/victorivanov/retrocast/internal/models"
	"github.com/victorivanov/retrocast/internal/permissions"
)

// MemberService handles member management business logic.
type MemberService struct {
	members database.MemberRepository
	guilds  database.GuildRepository
	roles   database.RoleRepository
	gateway gateway.Dispatcher
	perms   *PermissionChecker
}

// NewMemberService creates a MemberService.
func NewMemberService(
	members database.MemberRepository,
	guilds database.GuildRepository,
	roles database.RoleRepository,
	gw gateway.Dispatcher,
	perms *PermissionChecker,
) *MemberService {
	return &MemberService{
		members: members,
		guilds:  guilds,
		roles:   roles,
		gateway: gw,
		perms:   perms,
	}
}

// ListMembers returns members of a guild. Caller must be a member.
func (s *MemberService) ListMembers(ctx context.Context, guildID, userID int64, limit, offset int) ([]models.Member, error) {
	member, err := s.members.GetByGuildAndUser(ctx, guildID, userID)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if member == nil {
		return nil, NotFound("NOT_FOUND", "guild not found")
	}

	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	members, err := s.members.GetByGuildID(ctx, guildID, limit, offset)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if members == nil {
		members = []models.Member{}
	}
	pointers := make([]*models.Member, len(members))
	for i := range members {
		pointers[i] = &members[i]
	}
	if err := s.members.HydrateUsers(ctx, pointers); err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	return members, nil
}

// GetMember returns a specific member. Caller must be a member.
func (s *MemberService) GetMember(ctx context.Context, guildID, callerID, targetUserID int64) (*models.Member, error) {
	callerMember, err := s.members.GetByGuildAndUser(ctx, guildID, callerID)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if callerMember == nil {
		return nil, NotFound("NOT_FOUND", "guild not found")
	}

	member, err := s.members.GetByGuildAndUser(ctx, guildID, targetUserID)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if member == nil {
		return nil, NotFound("NOT_FOUND", "member not found")
	}

	if err := s.members.HydrateUsers(ctx, []*models.Member{member}); err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	return member, nil
}

// UpdateSelf updates the caller's own member profile (nickname).
func (s *MemberService) UpdateSelf(ctx context.Context, guildID, userID int64, nickname *string) (*models.Member, error) {
	return s.editMember(ctx, guildID, userID, false, func(ctx context.Context) (*models.Member, error) {
		return s.updateSelf(ctx, guildID, userID, nickname)
	})
}

func (s *MemberService) updateSelf(ctx context.Context, guildID, userID int64, nickname *string) (*models.Member, error) {
	member, err := s.members.GetByGuildAndUser(ctx, guildID, userID)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if member == nil {
		return nil, NotFound("NOT_FOUND", "guild not found")
	}

	if nickname != nil {
		if len(*nickname) > 32 {
			return nil, BadRequest("INVALID_NICKNAME", "nickname must be 32 characters or fewer")
		}
		if *nickname == "" {
			member.Nickname = nil
		} else {
			member.Nickname = nickname
		}
	}

	if err := s.members.Update(ctx, member); err != nil {
		return nil, err
	}

	return member, nil
}

// UpdateMember updates another member's nickname and/or roles.
func (s *MemberService) UpdateMember(ctx context.Context, guildID, callerID, targetUserID int64, nickname *string, roleIDs *[]int64) (*models.Member, error) {
	return s.editMember(ctx, guildID, targetUserID, roleIDs != nil, func(ctx context.Context) (*models.Member, error) {
		return s.updateMember(ctx, guildID, callerID, targetUserID, nickname, roleIDs)
	})
}

// The member, roles and user projection must succeed together. Follow the
// moderation lock order for role edits. Nickname changes only lock one member.
func (s *MemberService) editMember(ctx context.Context, guildID, userID int64, changingRoles bool, save func(context.Context) (*models.Member, error)) (*models.Member, error) {
	var member *models.Member
	err := database.InTransaction(ctx, s.guilds, func(ctx context.Context) error {
		if changingRoles {
			if err := database.LockGuildForModeration(ctx, s.guilds, guildID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return NotFound("NOT_FOUND", "guild not found")
				}
				return err
			}
		}
		if err := database.LockMemberForModeration(ctx, s.guilds, guildID, userID); err != nil {
			return err
		}
		var err error
		member, err = save(ctx)
		if err != nil {
			return err
		}
		if member == nil {
			return pgx.ErrNoRows
		}
		return s.members.HydrateUsers(ctx, []*models.Member{member})
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, NotFound("NOT_FOUND", "member not found")
		}
		var se *ServiceError
		if errors.As(err, &se) {
			return nil, se
		}
		return nil, Internal("INTERNAL", "internal server error")
	}
	s.gateway.DispatchToGuild(guildID, gateway.EventGuildMemberUpdate, member)
	return member, nil
}

func (s *MemberService) updateMember(ctx context.Context, guildID, callerID, targetUserID int64, nickname *string, roleIDs *[]int64) (*models.Member, error) {
	if nickname != nil {
		if err := s.perms.RequireGuildPermission(ctx, guildID, callerID, int64(permissions.PermManageNicknames)); err != nil {
			return nil, err
		}
	}
	if roleIDs != nil {
		if err := s.perms.RequireGuildPermission(ctx, guildID, callerID, int64(permissions.PermManageRoles)); err != nil {
			return nil, err
		}
	}

	member, err := s.members.GetByGuildAndUser(ctx, guildID, targetUserID)
	if err != nil {
		return nil, Internal("INTERNAL", "internal server error")
	}
	if member == nil {
		return nil, NotFound("NOT_FOUND", "member not found")
	}

	if nickname != nil && len(*nickname) > 32 {
		return nil, BadRequest("INVALID_NICKNAME", "nickname must be 32 characters or fewer")
	}
	var add, remove []int64

	if roleIDs != nil {
		guildRoles, err := s.roles.GetByGuildID(ctx, guildID)
		if err != nil {
			return nil, Internal("INTERNAL", "internal server error")
		}

		validRoles := make(map[int64]bool, len(guildRoles))
		for _, r := range guildRoles {
			if !r.IsDefault {
				validRoles[r.ID] = true
			}
		}

		isOwner, err := s.perms.IsGuildOwner(ctx, guildID, callerID)
		if err != nil {
			return nil, err
		}
		highest, err := s.perms.HighestRolePosition(ctx, guildID, callerID)
		if err != nil {
			return nil, err
		}
		requested := make(map[int64]bool, len(*roleIDs))
		for _, id := range *roleIDs {
			if !validRoles[id] {
				return nil, BadRequest("INVALID_ROLE", "invalid role ID")
			}
			requested[id] = true
		}
		current := make(map[int64]bool, len(member.Roles))
		for _, id := range member.Roles {
			if validRoles[id] {
				current[id] = true
			}
		}
		// Check every changed role against the same caller permissions.
		// Both the grant limit and hierarchy apply to removals and additions.
		var base permissions.Permission
		loaded := false
		for _, role := range guildRoles {
			if role.IsDefault || current[role.ID] == requested[role.ID] {
				continue
			}
			if !loaded {
				base, err = s.perms.GuildBasePermissions(ctx, guildID, callerID)
				if err != nil {
					return nil, err
				}
				loaded = true
			}
			if err := checkGrantPermissions(base, role.Permissions); err != nil {
				return nil, err
			}
			if !isOwner && role.Position >= highest {
				return nil, RoleHierarchyError("cannot change a role at or above your highest role")
			}
			if requested[role.ID] {
				add = append(add, role.ID)
			} else {
				remove = append(remove, role.ID)
			}
		}
	}

	if nickname != nil {
		if *nickname == "" {
			member.Nickname = nil
		} else {
			member.Nickname = nickname
		}
		if err := s.members.Update(ctx, member); err != nil {
			return nil, err
		}
	}

	if roleIDs != nil {
		if err := s.members.ApplyRoleChanges(ctx, guildID, targetUserID, add, remove); err != nil {
			return nil, err
		}

		member, err = s.members.GetByGuildAndUser(ctx, guildID, targetUserID)
		if err != nil {
			return nil, Internal("INTERNAL", "internal server error")
		}
	}

	return member, nil
}

// KickMember removes a member from the guild.
func (s *MemberService) KickMember(ctx context.Context, guildID, callerID, targetUserID int64) error {
	check := func(ctx context.Context) error {
		if err := s.perms.RequireGuildPermission(ctx, guildID, callerID, int64(permissions.PermKickMembers)); err != nil {
			return err
		}

		if callerID == targetUserID {
			return BadRequest("CANNOT_KICK_SELF", "cannot kick yourself")
		}

		guild, err := s.guilds.GetByID(ctx, guildID)
		if err != nil {
			return Internal("INTERNAL", "internal server error")
		}
		if guild == nil {
			return NotFound("NOT_FOUND", "guild not found")
		}

		if guild != nil && guild.OwnerID == targetUserID {
			return Forbidden("FORBIDDEN", "cannot kick the guild owner")
		}

		member, err := s.members.GetByGuildAndUser(ctx, guildID, targetUserID)
		if err != nil {
			return Internal("INTERNAL", "internal server error")
		}
		if member == nil {
			return NotFound("NOT_FOUND", "member not found")
		}

		if guild.OwnerID != callerID {
			callerPos, err := s.perms.HighestRolePosition(ctx, guildID, callerID)
			if err != nil {
				return err
			}
			targetPos, err := s.perms.HighestRolePosition(ctx, guildID, targetUserID)
			if err != nil {
				return err
			}
			if callerPos <= targetPos {
				return RoleHierarchyError("cannot kick a member at or above your highest role")
			}
		}

		return nil
	}
	if err := check(ctx); err != nil {
		return err
	}
	err := database.InTransaction(ctx, s.members, func(ctx context.Context) error {
		if err := database.LockGuildForModeration(ctx, s.members, guildID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return NotFound("UNKNOWN_GUILD", "guild no longer exists")
			}
			return err
		}
		if err := database.LockMemberForModeration(ctx, s.members, guildID, targetUserID); err != nil {
			return err
		}
		if err := check(ctx); err != nil {
			return err
		}
		err := s.members.Delete(ctx, guildID, targetUserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("NOT_FOUND", "member not found")
		}
		return err
	})
	if err != nil {
		var se *ServiceError
		if errors.As(err, &se) {
			return se
		}
		return Internal("INTERNAL", "internal server error")
	}

	s.gateway.UnsubscribeFromGuild(targetUserID, guildID)
	s.gateway.DispatchToGuild(guildID, gateway.EventGuildMemberRemove, map[string]any{"guild_id": strconv.FormatInt(guildID, 10), "user_id": strconv.FormatInt(targetUserID, 10)})
	s.gateway.DispatchToUser(targetUserID, gateway.EventGuildDelete, map[string]any{"id": strconv.FormatInt(guildID, 10)})
	return nil
}

// LeaveGuild allows a member to leave a guild. The owner cannot leave.
func (s *MemberService) LeaveGuild(ctx context.Context, guildID, userID int64) error {
	guild, err := s.guilds.GetByID(ctx, guildID)
	if err != nil {
		return Internal("INTERNAL", "internal server error")
	}
	if guild != nil && guild.OwnerID == userID {
		return Forbidden("FORBIDDEN", "guild owner cannot leave; transfer ownership or delete the guild")
	}

	member, err := s.members.GetByGuildAndUser(ctx, guildID, userID)
	if err != nil {
		return Internal("INTERNAL", "internal server error")
	}
	if member == nil {
		return NotFound("NOT_FOUND", "you are not a member of this guild")
	}

	if err := s.members.Delete(ctx, guildID, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("NOT_FOUND", "you are not a member of this guild")
		}
		return Internal("INTERNAL", "internal server error")
	}

	s.gateway.UnsubscribeFromGuild(userID, guildID)
	s.gateway.DispatchToGuild(guildID, gateway.EventGuildMemberRemove, map[string]any{"guild_id": strconv.FormatInt(guildID, 10), "user_id": strconv.FormatInt(userID, 10)})
	return nil
}
