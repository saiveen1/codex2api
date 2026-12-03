package database

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageTraceRoundTrip(t *testing.T) {
	db, err := New("sqlite", filepath.Join(t.TempDir(), "trace.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, input := range []*UsageLogInput{
		{Endpoint: "/v1/responses", Model: "gpt-5.6-sol", StatusCode: 429, RequestID: "gateway-1", UpstreamRequestID: "vendor-1", UpstreamProxyID: 12, UpstreamProxyName: "old proxy label", IsRetryAttempt: true},
		{Endpoint: "/v1/responses", Model: "gpt-5.6-sol", StatusCode: 200, RequestID: "gateway-1", UpstreamRequestID: "vendor-2", ImagegenRequestID: "nested-image", ImageSentModel: "gpt-image-2", ImageDriverModel: "driver", ImageReportedModel: "gpt-image-2-report", UpstreamProxyName: "direct/no_proxy"},
	} {
		if err := db.InsertUsageLog(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	db.flushLogs()
	logs, err := db.ListRecentUsageLogs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || logs[1].RequestID != "gateway-1" || logs[1].UpstreamRequestID != "vendor-1" || logs[1].UpstreamProxyID != 12 || logs[1].UpstreamProxyName != "old proxy label" {
		t.Fatalf("trace fields missing: %+v", logs)
	}
	if len(logs) != 2 || logs[0].ImagegenRequestID != "nested-image" || logs[0].ImageSentModel != "gpt-image-2" || logs[0].ImageDriverModel != "driver" || logs[0].ImageReportedModel != "gpt-image-2-report" || logs[1].ImageSentModel != "" {
		t.Fatalf("image roles missing or mixed across records: %+v", logs)
	}
	for _, filter := range []UsageLogFilter{
		{RequestID: "gateway-1"}, {UpstreamRequestID: "vendor-2"}, {Query: "vendor-2"}, {Query: "nested-image"},
	} {
		filter.Start = time.Now().Add(-time.Hour)
		filter.End = time.Now().Add(time.Hour)
		where, args := db.buildUsageLogWhere(filter)
		var n int
		if err := db.conn.QueryRowContext(ctx, "SELECT count(*) FROM usage_logs u WHERE "+where, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		want := 1
		if filter.RequestID != "" {
			want = 2
		}
		if n != want {
			t.Fatalf("filter %+v matched %d, want %d", filter, n, want)
		}
	}
	now := time.Now()
	filter := UsageLogFilter{Start: now.Add(-time.Hour), End: now.Add(time.Hour), Query: "nested-image", Page: 1, PageSize: 10}
	page, err := db.ListUsageLogsByTimeRangePaged(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Logs) != 1 || page.Logs[0].ImagegenRequestID != filter.Query {
		t.Fatalf("image trace lookup did not match the expected row: %+v", page)
	}
	stats, err := db.GetUsageStatsFiltered(ctx, filter.Start, filter.End, "", filter, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TodayRequests != 1 {
		t.Fatalf("image trace filter returned %d requests in range, want 1", stats.TodayRequests)
	}
}
