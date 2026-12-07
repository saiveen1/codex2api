package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestManualBindingReusesExclusiveProxyHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newAdminProxyTestDB(t)
	ctx := context.Background()
	owner, err := db.InsertAccount(ctx, "owner", "synthetic-owner", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.InsertAccount(ctx, "other", "synthetic-other", "")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := db.InsertAccount(ctx, "batch", "synthetic-batch", "")
	if err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://exclusive.example:8080"
	if _, err := db.InsertProxy(ctx, proxyURL, "exclusive"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateAccountProxyURL(ctx, owner, proxyURL); err != nil {
		t.Fatal(err)
	}
	store := newAdminProxyTestStore(t, db)
	handler := &Handler{db: db, store: store}
	router := gin.New()
	router.PATCH("/accounts/:id/scheduler", handler.UpdateAccountScheduler)
	router.POST("/accounts/batch-update", handler.BatchUpdateAccounts)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, fmt.Sprintf("/accounts/%d/scheduler", other), fmt.Sprintf(`{"proxy_url":%q}`, proxyURL)},
		{http.MethodPost, "/accounts/batch-update", fmt.Sprintf(`{"ids":[%d,%d],"proxy_url":%q}`, other, batch, proxyURL)},
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("method=%s status=%d body=%s", tc.method, recorder.Code, recorder.Body.String())
		}
	}
	for _, id := range []int64{owner, other, batch} {
		row, err := db.GetAccountByID(ctx, id)
		if err != nil || row.ProxyURL != proxyURL || !store.ProxyAllowedForAccount(id, proxyURL) {
			t.Fatalf("account %d not bound and authorized at runtime: %v", id, err)
		}
	}
	if store.ProxyAllowedForAccount(0, proxyURL) || store.NextProxy() == proxyURL {
		t.Fatal("explicit binding exposed the exclusive proxy to automatic routing")
	}
}

func TestManualProxyBindingClaimsAndPromotesHTTP(t *testing.T) {
	for _, reserved := range []bool{false, true} {
		t.Run(fmt.Sprintf("reserved=%t", reserved), func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			db := newAdminProxyTestDB(t)
			ctx := context.Background()
			owner, err := db.InsertAccount(ctx, "owner", "claim-owner", "")
			if err != nil {
				t.Fatal(err)
			}
			other, err := db.InsertAccount(ctx, "other", "claim-other", "")
			if err != nil {
				t.Fatal(err)
			}
			const url = "http://claim.example:8080"
			proxyID, err := db.InsertProxy(ctx, url, "claim")
			if err != nil {
				t.Fatal(err)
			}
			store := newAdminProxyTestStore(t, db)
			if reserved {
				if _, err := store.UpdateProxyAccess(ctx, proxyID, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			h := &Handler{db: db, store: store}
			router := gin.New()
			router.PATCH("/accounts/:id/scheduler", h.UpdateAccountScheduler)
			bind := func(id int64) *httptest.ResponseRecorder {
				r := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/accounts/%d/scheduler", id), strings.NewReader(fmt.Sprintf(`{"proxy_url":%q}`, url)))
				req.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(r, req)
				return r
			}
			if r := bind(owner); r.Code != http.StatusOK {
				t.Fatalf("claim: %d %s", r.Code, r.Body.String())
			}
			proxy, err := db.GetProxy(ctx, proxyID)
			if err != nil || !proxy.Exclusive || len(proxy.AllowedAccountIDs) != 1 || proxy.AllowedAccountIDs[0] != owner {
				t.Fatalf("proxy=%+v err=%v", proxy, err)
			}
			if !store.ProxyAllowedForAccount(owner, url) || store.ProxyAllowedForAccount(other, url) || store.NextProxy() == url {
				t.Fatal("runtime policy not published after claim")
			}
		})
	}
}
