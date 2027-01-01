package database

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/victorivanov/retrocast/internal/models"
)

// Exercise the transaction adapter without a pool. The PostgreSQL test forwards
// to its dedicated transaction. Offline cases supply pgx rows directly.
type memberPageTx struct {
	pgx.Tx
	rows  pgx.Rows
	calls int
	args  []any
}

func (tx *memberPageTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.calls++
	tx.args = args
	if tx.Tx != nil {
		return tx.Tx.Query(ctx, sql, args...)
	}
	if tx.calls != 1 {
		return nil, errors.New("unexpected second query for a member page")
	}
	return tx.rows, nil
}

type memberPageRows struct {
	pgx.Rows
	types  *pgtype.Map
	values [][][]byte
	err    error
	closed bool
}

func (r *memberPageRows) Close()     { r.closed = true }
func (r *memberPageRows) Err() error { return r.err }
func (r *memberPageRows) Next() bool { return len(r.values) > 0 }
func (r *memberPageRows) Scan(dest ...any) error {
	fields := []pgconn.FieldDescription{
		{DataTypeOID: pgtype.Int8OID}, {DataTypeOID: pgtype.Int8OID},
		{DataTypeOID: pgtype.VarcharOID}, {DataTypeOID: pgtype.TimestamptzOID},
		{DataTypeOID: pgtype.Int8ArrayOID},
	}
	row := r.values[0]
	r.values = r.values[1:]
	return pgx.ScanRow(r.types, fields, row, dest...)
}

func TestMemberPageSingleQuery(t *testing.T) {
	for _, size := range []int{0, 1, 100} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			rows := &memberPageRows{types: pgtype.NewMap()}
			for i := 0; i < size; i++ {
				row := [][]byte{[]byte("7"), []byte(strconv.Itoa(200 + i)), nil, []byte("2026-01-02 03:04:05+00"), []byte("{}")}
				if i%2 == 0 {
					row[2], row[4] = []byte("Ada"), []byte("{11,9007199254740993}")
				}
				rows.values = append(rows.values, row)
			}
			tx := &memberPageTx{rows: rows}
			ctx := context.WithValue(t.Context(), transactionKey{}, tx)
			got, err := NewMemberRepository(nil).GetByGuildID(ctx, 7, 100, 23)
			if err != nil {
				t.Fatal(err)
			}
			if tx.calls != 1 || !reflect.DeepEqual(tx.args, []any{int64(7), 100, 23}) || !rows.closed {
				t.Fatalf("queries=%d args=%v closed=%t", tx.calls, tx.args, rows.closed)
			}
			if len(got) != size || (size == 0 && got != nil) {
				t.Fatalf("size %d: unexpected page %#v", size, got)
			}
			for i, m := range got {
				if m.GuildID != 7 || m.UserID != int64(200+i) || m.User != nil || !m.JoinedAt.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
					t.Fatalf("member %d: %+v", i, m)
				}
				want := "[]"
				if i%2 == 0 {
					want = `["11","9007199254740993"]`
					if m.Nickname == nil || *m.Nickname != "Ada" {
						t.Fatalf("lost nickname on member %d", i)
					}
				} else if m.Nickname != nil || m.Roles != nil {
					t.Fatalf("absent nickname and roles must stay nil: %#v", m)
				}
				if raw, err := json.Marshal(m.Roles); err != nil || string(raw) != want {
					t.Fatalf("member %d: roles=%s want %s, err=%v", i, raw, want, err)
				}
			}
			t.Logf("%d members, %d query, cursor closed", size, tx.calls)
		})
	}
}

func TestMemberPageDiscardsPartialResults(t *testing.T) {
	for _, failure := range []string{"scan", "iteration"} {
		t.Run(failure, func(t *testing.T) {
			row := [][]byte{[]byte("7"), []byte("1"), nil, []byte("2026-01-02 03:04:05+00"), []byte("{10}")}
			rows := &memberPageRows{types: pgtype.NewMap(), values: [][][]byte{row}}
			if failure == "scan" {
				rows.values = append(rows.values, [][]byte{row[0], []byte("2"), nil, row[3], []byte("{bad}")})
			} else {
				rows.err = context.Canceled
			}
			ctx := context.WithValue(t.Context(), transactionKey{}, &memberPageTx{rows: rows})
			got, err := NewMemberRepository(nil).GetByGuildID(ctx, 7, 2, 0)
			if err == nil || got != nil || !rows.closed || (rows.err != nil && !errors.Is(err, rows.err)) {
				t.Fatalf("members=%v err=%v closed=%v", got, err, rows.closed)
			}
		})
	}
}

func TestMemberPagePostgres(t *testing.T) {
	dsn := os.Getenv("RETROCAST_MEMBER_TEST_DSN")
	if dsn == "" {
		t.Skip("set RETROCAST_MEMBER_TEST_DSN to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// All objects and rows are transaction-local. Deliberately insert tied
	// members and roles out of order and reuse a member ID in another guild.
	_, err = tx.Exec(ctx, `
		SET LOCAL search_path = pg_temp, pg_catalog;
		CREATE TEMP TABLE members (
			guild_id bigint, user_id bigint, nickname varchar(32), joined_at timestamptz NOT NULL,
			PRIMARY KEY (guild_id, user_id)
		) ON COMMIT DROP;
		CREATE TEMP TABLE member_roles (
			guild_id bigint, user_id bigint, role_id bigint,
			PRIMARY KEY (guild_id, user_id, role_id)
		) ON COMMIT DROP;
		INSERT INTO members VALUES
			(7, 30, NULL, '2026-01-02 00:00:00+00'),
			(7, 20, 'Ada', '2026-01-02 00:00:00+00'),
			(7, 40, NULL, '2026-01-01 00:00:00+00'),
			(7, 10, '', '2026-01-03 00:00:00+00'),
			(8, 20, NULL, '2026-01-01 00:00:00+00');
		INSERT INTO member_roles VALUES
			(7, 20, 9007199254740993), (7, 20, 11), (7, 10, 42), (8, 20, 99);
		INSERT INTO members
			SELECT 9, id, NULL, '2026-01-01 00:00:00+00' FROM generate_series(105, 1, -1) AS ids(id);
		INSERT INTO member_roles
			SELECT 9, id, id + 1000 FROM generate_series(1, 105) AS ids(id);
	`)
	if err != nil {
		t.Fatal(err)
	}
	counted := &memberPageTx{Tx: tx}
	ctx = context.WithValue(ctx, transactionKey{}, counted)
	repo := NewMemberRepository(nil)
	page := func(guild int64, limit, offset int, want ...int64) []models.Member {
		t.Helper()
		before := counted.calls
		got, err := repo.GetByGuildID(ctx, guild, limit, offset)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, m := range got {
			if m.GuildID != guild || m.User != nil {
				t.Fatalf("unexpected member: %+v", m)
			}
			ids = append(ids, m.UserID)
		}
		if counted.calls-before != 1 || !reflect.DeepEqual(ids, want) || (len(want) == 0 && got != nil) {
			t.Fatalf("guild=%d offset=%d queries=%d ids=%v want=%v", guild, offset, counted.calls-before, ids, want)
		}
		return got
	}
	first := page(7, 2, 0, 40, 20)
	second := page(7, 2, 2, 30, 10)
	if first[0].Roles != nil || second[0].Roles != nil || second[0].Nickname != nil ||
		first[1].Nickname == nil || *first[1].Nickname != "Ada" || second[1].Nickname == nil || *second[1].Nickname != "" ||
		!reflect.DeepEqual(first[1].Roles, models.StringIDs{11, 9007199254740993}) || !reflect.DeepEqual(second[1].Roles, models.StringIDs{42}) {
		t.Fatalf("incorrect member data: %#v %#v", first, second)
	}
	page(7, 100, 4)
	page(7, 0, 0)
	other := page(8, 100, 0, 20)
	if !reflect.DeepEqual(other[0].Roles, models.StringIDs{99}) {
		t.Fatalf("other guild roles: %v", other[0].Roles)
	}
	want := make([]int64, 100)
	for i := range want {
		want[i] = int64(i + 6)
	}
	for _, m := range page(9, 100, 5, want...) {
		if !reflect.DeepEqual(m.Roles, models.StringIDs{m.UserID + 1000}) {
			t.Fatalf("user %d got roles %v", m.UserID, m.Roles)
		}
	}
	t.Logf("one dedicated transaction, %d member pages, one query each", counted.calls)
}
