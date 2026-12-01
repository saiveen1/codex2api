package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestWSBusyDiagnosticPersistedPerAttempt(t *testing.T) {
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "busy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	failure := fmt.Errorf("transport: %w", NewWSBusyAcquireError(30*time.Second, "7", "intelligence_check", "slots_busy"))
	setCodexSelectionAttempt(c, &auth.Account{DBID: 7}, 1, auth.AccountSelectionFresh, "/v1/responses", "test", true)
	noteCodexSelectionRequestError(c, failure, classifyTransportFailure(failure), true)
	(&Handler{db: db}).finishCodexSelectionAttempt(c, true)
	db.FlushUsageLogs()
	rows, err := db.ListRecentUsageLogs(t.Context(), 2)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	r := rows[0]
	e := gjson.Get(r.DiagnosticContext, "attempt.ws_busy")
	if r.UpstreamErrorKind != upstreamErrorKindWsBusyAcquire || !r.IsRetryAttempt || r.TotalTokens != 0 || e.Get("connection_id").String() != "7" || e.Get("holder").String() != "intelligence_check" || e.Get("overflow").String() != "slots_busy" {
		t.Fatalf("missing attempt evidence: %+v", r)
	}
}

func TestWSBusyDiagnosticRejectsRawLabels(t *testing.T) {
	const private = "private-session-id"
	err := NewWSBusyAcquireError(time.Second, private, private, private)
	data, marshalErr := json.Marshal(wsBusyEvidence(err))
	if marshalErr != nil || string(data) != `{"holder":"unknown","overflow":"unknown"}` || strings.Contains(err.Error(), private) {
		t.Fatalf("unexpected diagnostic %s (%v)", data, marshalErr)
	}
	if diagnosticTransportKind(err) != upstreamErrorKindWsBusyAcquire || wsBusyEvidence(errors.New("waiting for busy session")) != nil {
		t.Fatal("legacy text is not evidence of a holder")
	}
}
