package app

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mimo/personal-os/internal/config"
)

func TestFinanceOpeningIntegration(t *testing.T) {
	dsn := os.Getenv("MIMO_MIGRATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("disposable test database required")
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}

	if u.Hostname() != "127.0.0.1" ||
		u.Path != "/mimo_test" ||
		u.User == nil ||
		u.User.Username() != "mimo_test" {
		t.Fatal("refusing non-disposable database")
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), 2*time.Minute,
	)
	defer cancel()

	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(
		ctx, `DROP SCHEMA IF EXISTS mimo CASCADE`,
	); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 9; i++ {
		body, err := os.ReadFile(filepath.Join(
			"..", "..", "db", "migrations",
			migrationName(i),
		))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := db.Exec(
			ctx, string(body),
			pgx.QueryExecModeSimpleProtocol,
		); err != nil {
			t.Fatalf("migration %d: %v", i, err)
		}
	}

	seedMultiUser(t, ctx, db)

	a := New(db, config.Config{
		APIToken: "legacy-test-token-which-is-long-enough",
		OwnerID:  "me",
	})

	h := a.Routes()

	const token = "neura-token"
	const path = "/v1/finance/accounts"

	create := func(body string) string {
		t.Helper()
		out := apiJSON(
			t, h, token, http.MethodPost,
			path, body, http.StatusCreated,
		)
		id, ok := out["id"].(string)
		if !ok || id == "" {
			t.Fatalf("invalid account: %#v", out)
		}
		return id
	}

	mandiri := create(`{
		"name":"Mandiri Test",
		"kind":"bank",
		"opening_balance_idr":1000000,
		"opening_timestamp":"2026-11-02T17:58:00+07:00"
	}`)

	cash := create(`{
		"name":"Cash Test",
		"kind":"cash",
		"opening_balance_idr":0
	}`)

	liability := create(`{
		"name":"PayLater Test",
		"kind":"paylater",
		"opening_balance_idr":100000,
		"credit_limit_idr":500000,
		"opening_timestamp":"2026-11-02T17:58:00+07:00"
	}`)

	insert := func(
		kind string,
		amount int64,
		from, to, timestamp, status string,
	) {
		t.Helper()
		_, err := db.Exec(ctx, `
			INSERT INTO mimo.finance_transactions (
				owner_id, type, amount_idr,
				from_account_id, to_account_id,
				occurred_at, status
			)
			VALUES (
				'me', $1, $2,
				NULLIF($3, '')::uuid,
				NULLIF($4, '')::uuid,
				$5::text::timestamptz, $6
			)
		`, kind, amount, from, to, timestamp, status)
		if err != nil {
			t.Fatal(err)
		}
	}

	before := "2026-11-02T17:57:00+07:00"
	boundary := "2026-11-02T17:58:00+07:00"
	after := "2026-11-02T17:59:00+07:00"

	insert("expense", 50000, mandiri, "", before, "posted")
	insert("expense", 25000, mandiri, "", boundary, "posted")
	insert("expense", 100000, mandiri, "", after, "posted")
	insert("income", 200000, "", mandiri, after, "posted")
	insert("expense", 75000, mandiri, "", after, "voided")
	insert("transfer", 150000, mandiri, cash, after, "posted")
	insert("income", 10000, "", cash, before, "posted")

	insert("liability_purchase", 50000, "", liability, before, "posted")
	insert("liability_purchase", 20000, "", liability, after, "posted")
	insert("liability_fee", 5000, "", liability, after, "posted")
	insert("debt_repayment", 10000, cash, liability, after, "posted")

	assertAmount := func(
		row map[string]any, key string, want int64,
	) {
		t.Helper()
		n, ok := row[key].(float64)
		if !ok || n != float64(want) {
			t.Fatalf(
				"%s: got %v, want %d",
				key, row[key], want,
			)
		}
	}

	get := func(id string) map[string]any {
		t.Helper()
		return apiJSON(
			t, h, token, http.MethodGet,
			path+"/"+id, "", http.StatusOK,
		)
	}

	t.Run("mandiri_cutoff", func(t *testing.T) {
		assertAmount(get(mandiri), "balance_idr", 950000)
	})

	t.Run("legacy_null_cutoff", func(t *testing.T) {
		assertAmount(get(cash), "balance_idr", 150000)
	})

	t.Run("liability_and_credit", func(t *testing.T) {
		row := get(liability)
		assertAmount(row, "balance_idr", 115000)
		assertAmount(row, "available_credit_idr", 385000)
	})

	checkRows := func(
		out map[string]any, field, idField string,
	) {
		t.Helper()
		items, ok := out[field].([]any)
		if !ok {
			t.Fatalf("invalid %s: %#v", field, out)
		}

		expected := map[string]int64{
			mandiri:   950000,
			cash:      150000,
			liability: 115000,
		}

		for _, item := range items {
			row := item.(map[string]any)
			id := fmt.Sprint(row[idField])

			if want, ok := expected[id]; ok {
				assertAmount(row, "balance_idr", want)
				if field == "items" && id == liability {
					assertAmount(
						row, "available_credit_idr", 385000,
					)
				}
				delete(expected, id)
			}
		}

		if len(expected) != 0 {
			t.Fatalf("missing accounts: %v", expected)
		}
	}

	t.Run("account_list", func(t *testing.T) {
		out := apiJSON(
			t, h, token, http.MethodGet,
			path, "", http.StatusOK,
		)
		checkRows(out, "items", "id")
	})

	t.Run("summary_and_net_worth", func(t *testing.T) {
		out := apiJSON(
			t, h, token, http.MethodGet,
			"/v1/finance/summary?from=2026-11-01&to=2026-12-01",
			"", http.StatusOK,
		)

		assertAmount(out, "total_assets_idr", 1100000)
		assertAmount(out, "total_liabilities_idr", 115000)
		assertAmount(out, "net_worth_idr", 985000)
		checkRows(out, "outstanding_liabilities", "account_id")
	})

	t.Run("owner_isolation", func(t *testing.T) {
		apiJSON(
			t, h, "najwa-token", http.MethodGet,
			path+"/"+mandiri, "", http.StatusNotFound,
		)
	})
}
