package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestCaseAndClientDeletion(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	clientID := callAPI(t, a, owner, http.MethodPost, "/clients", `{"name":"保留关联的客户"}`, 201)["id"].(string)
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{"title":"待删除案件","clientId":%q}`, clientID), 201)["id"].(string)
	casePath := "/cases/" + caseID
	callAPI(t, a, owner, http.MethodPost, casePath+"/collaborators", fmt.Sprintf(`{"email":%q}`, collaborator.Email), 201)
	sessionID := callAPI(t, a, owner, http.MethodPost, "/ai/sessions", fmt.Sprintf(`{"caseId":%q}`, caseID), 201)["id"].(string)
	run := callAPI(t, a, owner, http.MethodPost, "/ai/sessions/"+sessionID+"/runs", `{"message":"待取消任务"}`, 202)
	runID := uuid.MustParse(run["runId"].(string))
	jobID := uuid.MustParse(run["jobId"].(string))

	callAPI(t, a, collaborator, http.MethodDelete, casePath, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, "/clients/"+clientID, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodGet, "/clients/"+clientID, "", http.StatusNotFound)
	if detail := callAPI(t, a, owner, http.MethodGet, casePath, "", http.StatusOK); detail["clientId"] != nil {
		t.Fatalf("deleted client remained visible in case detail: %v", detail)
	}
	callAPI(t, a, owner, http.MethodDelete, casePath, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodGet, casePath, "", http.StatusNotFound)
	callAPI(t, a, collaborator, http.MethodGet, casePath, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, casePath, "", http.StatusNotFound)
	var runStatus, jobStatus, errorCode string
	if err := a.DB.QueryRow(context.Background(), `SELECT r.status,j.status,r.error_code FROM ai_runs r JOIN jobs j ON j.payload->>'runId'=r.id::text WHERE r.id=$1 AND j.id=$2`, runID, jobID).Scan(&runStatus, &jobStatus, &errorCode); err != nil {
		t.Fatal(err)
	}
	if runStatus != "failed" || jobStatus != "failed" || errorCode != "CASE_DELETED" {
		t.Fatalf("case deletion did not stop the queued Agent run: run=%s job=%s error=%s", runStatus, jobStatus, errorCode)
	}
	if items := callAPI(t, a, owner, http.MethodGet, "/cases", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("soft-deleted case remained in list: %v", items)
	}
}

func TestDeleteCaseChildren(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"案件子资源"}`, 201)["id"].(string)
	casePath := "/cases/" + caseID
	callAPI(t, a, owner, http.MethodPost, casePath+"/collaborators", fmt.Sprintf(`{"email":%q}`, collaborator.Email), 201)

	matterID := callAPI(t, a, owner, http.MethodPost, casePath+"/matters", `{"matterType":"other","title":"待办事项"}`, 201)["id"].(string)
	partyID := callAPI(t, a, owner, http.MethodPost, casePath+"/parties", `{"name":"当事人甲","partyRole":"plaintiff"}`, 201)["id"].(string)
	callAPI(t, a, collaborator, http.MethodDelete, casePath+"/matters/"+matterID, "", http.StatusNotFound)
	callAPI(t, a, collaborator, http.MethodDelete, casePath+"/parties/"+partyID, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, casePath+"/matters/"+matterID, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodDelete, casePath+"/parties/"+partyID, "", http.StatusNoContent)
	if items := callAPI(t, a, owner, http.MethodGet, casePath+"/matters", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted matter remained visible: %v", items)
	}
	if items := callAPI(t, a, owner, http.MethodGet, casePath+"/parties", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted party remained visible: %v", items)
	}
}

func TestDeleteDocuments(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"文档删除权限"}`, 201)["id"].(string)
	casePath := "/cases/" + caseID
	callAPI(t, a, owner, http.MethodPost, casePath+"/collaborators", fmt.Sprintf(`{"email":%q}`, collaborator.Email), 201)
	var documentID string
	if err := a.DB.QueryRow(context.Background(), `INSERT INTO documents(case_id,owner_id,title,visibility) VALUES($1,$2,'共享材料','shared') RETURNING id`, caseID, owner.ID).Scan(&documentID); err != nil {
		t.Fatal(err)
	}
	var collaboratorDocumentID string
	if err := a.DB.QueryRow(context.Background(), `INSERT INTO documents(case_id,owner_id,title,visibility) VALUES($1,$2,'协作者材料','shared') RETURNING id`, caseID, collaborator.ID).Scan(&collaboratorDocumentID); err != nil {
		t.Fatal(err)
	}
	documentPath := "/documents/" + documentID
	callAPI(t, a, collaborator, http.MethodDelete, documentPath, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, documentPath, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodGet, documentPath, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, documentPath, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, "/documents/"+collaboratorDocumentID, "", http.StatusNoContent)
}

func TestDeletePlannerResources(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	collaborator := testUser(t, a, "lawyer")
	outsider := testUser(t, a, "lawyer")
	caseID := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"协作日程待办"}`, 201)["id"].(string)
	casePath := "/cases/" + caseID
	callAPI(t, a, owner, http.MethodPost, casePath+"/collaborators", fmt.Sprintf(`{"email":%q}`, collaborator.Email), 201)
	privateEvent := callAPI(t, a, owner, http.MethodPost, "/calendar-events", `{"title":"私人日程"}`, 201)["id"].(string)
	sharedEvent := callAPI(t, a, owner, http.MethodPost, "/calendar-events", fmt.Sprintf(`{"caseId":%q,"title":"共享日程","visibility":"collaborative"}`, caseID), 201)["id"].(string)
	sharedTask := callAPI(t, a, owner, http.MethodPost, "/tasks", fmt.Sprintf(`{"caseId":%q,"title":"共享待办","visibility":"collaborative"}`, caseID), 201)["id"].(string)

	callAPI(t, a, outsider, http.MethodDelete, "/calendar-events/"+privateEvent, "", http.StatusNotFound)
	callAPI(t, a, outsider, http.MethodDelete, "/tasks/"+sharedTask, "", http.StatusNotFound)
	callAPI(t, a, collaborator, http.MethodDelete, "/calendar-events/"+sharedEvent, "", http.StatusNoContent)
	callAPI(t, a, collaborator, http.MethodDelete, "/tasks/"+sharedTask, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodDelete, "/calendar-events/"+privateEvent, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodDelete, "/calendar-events/"+privateEvent, "", http.StatusNotFound)
	if items := callAPI(t, a, owner, http.MethodGet, "/calendar-events", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted events remained visible: %v", items)
	}
	if items := callAPI(t, a, owner, http.MethodGet, "/tasks", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted tasks remained visible: %v", items)
	}
}

func TestDeleteFinancialEntry(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	id := callAPI(t, a, owner, http.MethodPost, "/financial-entries", `{"entryType":"income","amount":"25.00","occurredOn":"2026-12-05"}`, 201)["id"].(string)
	path := "/financial-entries/" + id
	callAPI(t, a, other, http.MethodDelete, path, "", http.StatusNotFound)
	callAPI(t, a, owner, http.MethodDelete, path, "", http.StatusNoContent)
	callAPI(t, a, owner, http.MethodDelete, path, "", http.StatusNotFound)
	if items := callAPI(t, a, owner, http.MethodGet, "/financial-entries?from=2026-12-01&to=2026-12-31", "", http.StatusOK)["items"].([]any); len(items) != 0 {
		t.Fatalf("deleted financial entry remained visible: %v", items)
	}
	summary := callAPI(t, a, owner, http.MethodGet, "/finance/summary?from=2026-12-01&to=2026-12-31", "", http.StatusOK)
	if summary["income"] != "0.00" || summary["balance"] != "0.00" {
		t.Fatalf("deleted financial entry remained in summary: %v", summary)
	}
}
