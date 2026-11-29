package database

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBatchUpdateAccountMetadataConcurrentTagDeltas(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv("CODEX2API_TEST_POSTGRES_DSN") == "" {
				t.Skip("requires isolated CODEX2API_TEST_POSTGRES_DSN")
			}
			db := pendingAccountDB(t, dialect)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			const edits = 8
			ids := make([]int64, 0, 2)
			for _, name := range []string{"tag-delta-a", "tag-delta-b"} {
				id, err := db.InsertAccount(ctx, name, "rt_"+name, "")
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
				tags := []string{name}
				for i := 0; i < edits; i++ {
					tags = append(tags, fmt.Sprintf("Drop-%d", i))
				}
				if err := db.SetAccountTags(ctx, id, tags); err != nil {
					t.Fatal(err)
				}
			}

			start := make(chan struct{})
			results := make(chan error, 2*edits)
			mutate := func(scope []int64, mode AccountTagsMode, tag string) {
				<-start
				updated, _, err := db.BatchUpdateAccountMetadataWithTags(ctx, scope, BatchAccountMetadataUpdate{
					Tags:     OptionalStringSlice{Set: true, Values: []string{tag}},
					TagsMode: mode,
				})
				if err == nil && !slices.Equal(updated, ids) {
					err = fmt.Errorf("updated IDs = %v, want %v", updated, ids)
				}
				if err != nil {
					err = fmt.Errorf("%s %s: %w", mode, tag, err)
				}
				results <- err
			}
			for i := 0; i < edits; i++ {
				go mutate(ids, AccountTagsAdd, fmt.Sprintf(" new-%d ", i))
				go mutate([]int64{ids[1], ids[0]}, AccountTagsRemove, fmt.Sprintf("drop-%d", i))
			}
			close(start)
			for range 2 * edits {
				if err := <-results; err != nil {
					t.Error(err)
				}
			}
			for i, id := range ids {
				row, err := db.GetAccountByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"tag-delta-a"}
				if i == 1 {
					want[0] = "tag-delta-b"
				}
				for j := 0; j < edits; j++ {
					want = append(want, fmt.Sprintf("new-%d", j))
				}
				slices.Sort(want)
				slices.Sort(row.Tags)
				if !slices.Equal(row.Tags, want) {
					t.Errorf("account %d tags = %v, want %v", id, row.Tags, want)
				}
			}
		})
	}
}

func TestBatchUpdateAccountMetadataSkipsNoOpTagWrites(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv("CODEX2API_TEST_POSTGRES_DSN") == "" {
				t.Skip("requires isolated CODEX2API_TEST_POSTGRES_DSN")
			}
			db := pendingAccountDB(t, dialect)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			insert := func(name string, tags []string) int64 {
				t.Helper()
				id, err := db.InsertAccount(ctx, name, "rt_"+name, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := db.SetAccountTags(ctx, id, tags); err != nil {
					t.Fatal(err)
				}
				return id
			}
			secondTags := []string{" Ops ", "Second"}
			first := insert("change-tags", []string{"First"})
			second := insert("keep-tags", secondTags)
			ids := []int64{first, second}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.conn.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE accounts SET updated_at = '2000-06-15 00:00:00' WHERE id IN ($1, $2)`, first, second)
			const writeError = "unexpected tag write on second account"
			trigger := `CREATE TRIGGER reject_tag_write BEFORE UPDATE OF tags ON accounts`
			condition := fmt.Sprintf(`NEW.id = %d`, second)
			if db.isSQLite() {
				exec(trigger + ` WHEN ` + condition + ` BEGIN SELECT RAISE(ABORT, '` + writeError + `'); END`)
			} else {
				exec(`CREATE FUNCTION reject_tag_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '` + writeError + `'; END; $$`)
				exec(trigger + ` FOR EACH ROW WHEN (` + condition + `) EXECUTE FUNCTION reject_tag_write()`)
			}
			read := func(id int64) *AccountRow {
				t.Helper()
				row, err := db.GetAccountByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return row
			}
			sentinel := read(second).UpdatedAt
			for _, tc := range []struct {
				mode AccountTagsMode
				tag  string
			}{
				{AccountTagsAdd, " ops "},
				{AccountTagsRemove, "absent"},
			} {
				updated, tags, err := db.BatchUpdateAccountMetadataWithTags(ctx, []int64{second, second + 1000}, BatchAccountMetadataUpdate{
					Tags:     OptionalStringSlice{Set: true, Values: []string{tc.tag}},
					TagsMode: tc.mode,
				})
				if err != nil || !slices.Equal(updated, []int64{second}) || len(tags) != 1 || !slices.Equal(tags[second], secondTags) {
					t.Fatalf("no-op %s: IDs = %v, tags = %v, error = %v", tc.mode, updated, tags, err)
				}
				if row := read(second); !slices.Equal(row.Tags, secondTags) || !row.UpdatedAt.Equal(sentinel) {
					t.Fatalf("no-op %s rewrote the account: tags = %v, updated_at = %v", tc.mode, row.Tags, row.UpdatedAt)
				}
			}

			update := BatchAccountMetadataUpdate{
				Tags:         OptionalStringSlice{Set: true, Values: []string{"ops"}},
				TagsMode:     AccountTagsAdd,
				SkipWarmTier: OptionalBool{Set: true, Value: true},
			}
			updated, tags, err := db.BatchUpdateAccountMetadataWithTags(ctx, ids, update)
			wantFirst := []string{"First", "ops"}
			if err != nil || !slices.Equal(updated, ids) || len(tags) != 2 || !slices.Equal(tags[first], wantFirst) || !slices.Equal(tags[second], secondTags) {
				t.Fatalf("mixed update: IDs = %v, tags = %v, error = %v", updated, tags, err)
			}
			for _, id := range ids {
				if row := read(id); !row.SkipWarmTier || !slices.Equal(row.Tags, tags[id]) || row.UpdatedAt.Equal(sentinel) {
					t.Fatalf("mixed update account %d: skip_warm_tier = %t, tags = %v, updated_at = %v", id, row.SkipWarmTier, row.Tags, row.UpdatedAt)
				}
			}

			// A real write to the protected row must still roll back the whole batch.
			update.TagsMode = AccountTagsRemove
			update.SkipWarmTier.Value = false
			failedIDs, failedTags, err := db.BatchUpdateAccountMetadataWithTags(ctx, ids, update)
			if err == nil || !strings.Contains(err.Error(), writeError) || failedIDs != nil || failedTags != nil {
				t.Fatalf("failed update: IDs = %v, tags = %v, error = %v", failedIDs, failedTags, err)
			}
			for _, id := range ids {
				if row := read(id); !row.SkipWarmTier || !slices.Equal(row.Tags, tags[id]) {
					t.Fatalf("failed update changed account %d: skip_warm_tier = %t, tags = %v", id, row.SkipWarmTier, row.Tags)
				}
			}
		})
	}
}
