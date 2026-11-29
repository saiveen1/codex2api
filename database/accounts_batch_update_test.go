package database

import (
	"context"
	"fmt"
	"os"
	"slices"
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
