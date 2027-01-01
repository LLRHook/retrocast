package database

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/victorivanov/retrocast/internal/models"
)

type memberRepo struct {
	pool *pgxpool.Pool
}

func NewMemberRepository(pool *pgxpool.Pool) MemberRepository {
	return &memberRepo{pool: pool}
}

func (r *memberRepo) Create(ctx context.Context, member *models.Member) error {
	_, err := queryDB(ctx, r.pool).Exec(ctx,
		`INSERT INTO members (guild_id, user_id, nickname, joined_at)
		 VALUES ($1, $2, $3, $4)`,
		member.GuildID, member.UserID, member.Nickname, member.JoinedAt,
	)
	return err
}

func (r *memberRepo) GetByGuildAndUser(ctx context.Context, guildID, userID int64) (*models.Member, error) {
	m := &models.Member{}
	var roles []int64
	err := queryDB(ctx, r.pool).QueryRow(ctx,
		`SELECT m.guild_id, m.user_id, m.nickname, m.joined_at,
		        ARRAY(SELECT mr.role_id
		              FROM member_roles AS mr
		              WHERE mr.guild_id = m.guild_id AND mr.user_id = m.user_id
		              ORDER BY mr.role_id)
		 FROM members AS m WHERE m.guild_id = $1 AND m.user_id = $2`, guildID, userID,
	).Scan(&m.GuildID, &m.UserID, &m.Nickname, &m.JoinedAt, &roles)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(roles) > 0 {
		m.Roles = roles
	}
	return m, nil
}

func (r *memberRepo) CountByGuildID(ctx context.Context, guildID int64) (int, error) {
	var count int
	err := queryDB(ctx, r.pool).QueryRow(ctx,
		`SELECT count(*) FROM members WHERE guild_id = $1`, guildID,
	).Scan(&count)
	return count, err
}

func (r *memberRepo) GetByGuildID(ctx context.Context, guildID int64, limit, offset int) ([]models.Member, error) {
	// Page members before looking up roles. Both parts use the same snapshot
	// and connection, including when the caller provides a transaction.
	rows, err := queryDB(ctx, r.pool).Query(ctx,
		`SELECT p.guild_id, p.user_id, p.nickname, p.joined_at,
		        ARRAY(SELECT mr.role_id
		              FROM member_roles AS mr
		              WHERE mr.guild_id = p.guild_id AND mr.user_id = p.user_id
		              ORDER BY mr.role_id)
		 FROM (
		     SELECT guild_id, user_id, nickname, joined_at
		     FROM members WHERE guild_id = $1
		     ORDER BY joined_at, user_id
		     LIMIT $2 OFFSET $3
		 ) AS p
		 ORDER BY p.joined_at, p.user_id`, guildID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []models.Member
	for rows.Next() {
		var m models.Member
		var roles []int64
		if err := rows.Scan(&m.GuildID, &m.UserID, &m.Nickname, &m.JoinedAt, &roles); err != nil {
			return nil, err
		}
		// ARRAY returns {} for no matches. Keep the repository's nil slice.
		if len(roles) != 0 {
			m.Roles = roles
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}

func (r *memberRepo) Update(ctx context.Context, member *models.Member) error {
	result, err := queryDB(ctx, r.pool).Exec(ctx,
		`UPDATE members SET nickname = $3
		 WHERE guild_id = $1 AND user_id = $2`,
		member.GuildID, member.UserID, member.Nickname,
	)
	if err == nil && result.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

func (r *memberRepo) Delete(ctx context.Context, guildID, userID int64) error {
	result, err := queryDB(ctx, r.pool).Exec(ctx,
		`DELETE FROM members WHERE guild_id = $1 AND user_id = $2`, guildID, userID,
	)
	if err == nil && result.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

func (r *memberRepo) AddRole(ctx context.Context, guildID, userID, roleID int64) error {
	_, err := queryDB(ctx, r.pool).Exec(ctx,
		`INSERT INTO member_roles (guild_id, user_id, role_id)
		 VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`,
		guildID, userID, roleID,
	)
	return err
}

func (r *memberRepo) RemoveRole(ctx context.Context, guildID, userID, roleID int64) error {
	_, err := queryDB(ctx, r.pool).Exec(ctx,
		`DELETE FROM member_roles WHERE guild_id = $1 AND user_id = $2 AND role_id = $3`,
		guildID, userID, roleID,
	)
	return err
}

// ApplyRoleChanges applies the disjoint, validated role sets in a single
// statement. An empty set on either side leaves the other operation intact.
func (r *memberRepo) ApplyRoleChanges(ctx context.Context, guildID, userID int64, add, remove []int64) error {
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	_, err := queryDB(ctx, r.pool).Exec(ctx,
		`WITH removed AS (
		    DELETE FROM member_roles WHERE guild_id=$1 AND user_id=$2
		      AND role_id = ANY($4::bigint[])
		 )
		 INSERT INTO member_roles (guild_id, user_id, role_id)
		 SELECT $1, $2, role_id FROM unnest($3::bigint[]) AS ids(role_id)
		 ON CONFLICT DO NOTHING`, guildID, userID, add, remove)
	return err
}

func (r *memberRepo) transactionPool() *pgxpool.Pool { return r.pool }

// HydrateUsers performs one identity query for the whole page. Missing users
// retain an absent projection (useful for incomplete imported member records).
func (r *memberRepo) HydrateUsers(ctx context.Context, members []*models.Member) error {
	if len(members) == 0 {
		return nil
	}
	ids := make([]int64, len(members))
	for i, m := range members {
		ids[i] = m.UserID
		m.User = nil
	}
	rows, err := queryDB(ctx, r.pool).Query(ctx, `SELECT id, username, display_name, avatar_hash FROM users WHERE id = ANY($1)`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	users := make(map[int64]*models.MemberUser, len(members))
	for rows.Next() {
		u := &models.MemberUser{}
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &u.AvatarHash); err != nil {
			return err
		}
		users[u.ID] = u
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range members {
		m.User = users[m.UserID]
	}
	return nil
}
