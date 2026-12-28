package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestCaseIntake(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	colleague := testUser(t, a, "lawyer")
	options := callAPI(t, a, owner, http.MethodGet, "/cases/options", "", 200)
	if len(options["causes"].([]any)) == 0 || len(options["partyRoles"].([]any)) == 0 {
		t.Fatalf("missing intake options: %v", options)
	}
	legacy := callAPI(t, a, owner, http.MethodPost, "/cases", `{"title":"旧客户端"}`, 201)
	legacyDetail := callAPI(t, a, owner, http.MethodGet, "/cases/"+legacy["id"].(string), "", 200)
	if legacyDetail["businessType"] != "consultation" || legacyDetail["stage"] != "intake" || legacyDetail["clientId"] != nil {
		t.Fatalf("legacy defaults changed: %v", legacyDetail)
	}

	result := callAPI(t, a, owner, http.MethodPost, "/cases", `{
		"title":"借款争议", "cause":"民间借贷纠纷", "caseNumber":"J-2026-01", "courtCaseNumber":"（2026）京0105民初10号",
		"caseCategory":"civil", "proceedingType":"first_instance", "privateNotes":"私有",
		"newClient":{"name":" 张三 ","phone":"13800000000"}, "engagementDate":"2026-12-01",
		"representationSide":"原告", "representationAuthority":"一般授权", "courtName":"某区人民法院",
		"courtDivision":"民庭", "courtAddress":"某路一号", "judgeName":"王法官", "judgePhone":"12345678",
		"clerkName":"刘书记员", "clerkPhone":"12345679", "intakeDate":"2026-12-02", "filingDate":"2026-12-03",
		"hearingAt":"2026-12-25T09:30:00+08:00", "limitationDate":"2027-09-01",
		"facts":"借款到期未还", "claims":"返还本金", "disputeIssues":"是否已清偿",
		"opposingLawyerName":"李律师", "opposingLawFirm":"某某律所", "opposingLawyerPhone":"13900000000",
		"parties":[{"name":"张三","partyRole":"plaintiff","useCaseClient":true},{"name":"李四","partyRole":"defendant"}]
	}`, 201)
	path := "/cases/" + result["id"].(string)
	clientID := result["clientId"].(string)
	if len(result["partyIds"].([]any)) != 2 {
		t.Fatalf("missing party IDs: %v", result)
	}
	client := callAPI(t, a, owner, http.MethodGet, "/clients/"+clientID, "", 200)
	if client["name"] != "张三" || client["clientType"] != "individual" {
		t.Fatalf("unexpected inline client: %v", client)
	}
	if clients := callAPI(t, a, owner, http.MethodGet, "/clients?q=13800000000", "", 200); len(clients["items"].([]any)) != 1 {
		t.Fatalf("client search failed: %v", clients)
	}
	detail := callAPI(t, a, owner, http.MethodGet, path, "", 200)
	for key, want := range map[string]string{
		"caseNumber": "J-2026-01", "courtCaseNumber": "（2026）京0105民初10号", "caseCategory": "civil", "proceedingType": "first_instance",
		"clientId": clientID, "engagementDate": "2026-12-01", "representationSide": "原告", "representationAuthority": "一般授权",
		"courtName": "某区人民法院", "courtDivision": "民庭", "courtAddress": "某路一号", "judgeName": "王法官", "judgePhone": "12345678",
		"clerkName": "刘书记员", "clerkPhone": "12345679", "intakeDate": "2026-12-02", "filingDate": "2026-12-03",
		"hearingAt": "2026-12-25T01:30:00Z", "limitationDate": "2027-09-01", "facts": "借款到期未还", "claims": "返还本金",
		"disputeIssues": "是否已清偿", "opposingLawyerName": "李律师", "opposingLawFirm": "某某律所", "opposingLawyerPhone": "13900000000",
	} {
		if detail[key] != want {
			t.Errorf("%s = %v, want %s", key, detail[key], want)
		}
	}
	parties := callAPI(t, a, owner, http.MethodGet, path+"/parties", "", 200)["items"].([]any)
	if len(parties) != 2 {
		t.Fatalf("missing case parties: %v", parties)
	}
	for _, item := range parties {
		party := item.(map[string]any)
		if party["partyRole"] == "plaintiff" && party["clientId"] != clientID {
			t.Errorf("party not linked to the inline client: %v", party)
		}
	}
	for _, searchPath := range []string{"/cases?q=民初10号", "/search?q=J-2026-01"} {
		if search := callAPI(t, a, owner, http.MethodGet, searchPath, "", 200); len(search["items"].([]any)) != 1 {
			t.Errorf("number search failed: %v", search)
		}
	}

	callAPI(t, a, owner, http.MethodPost, path+"/collaborators", fmt.Sprintf(`{"email":%q}`, colleague.Email), 201)
	shared := callAPI(t, a, colleague, http.MethodGet, path, "", 200)
	for _, key := range []string{"clientId", "privateNotes"} {
		if _, ok := shared[key]; ok {
			t.Errorf("collaborator received private field %s", key)
		}
	}
	sharedParties := callAPI(t, a, colleague, http.MethodGet, path+"/parties", "", 200)["items"].([]any)
	for _, item := range sharedParties {
		if party := item.(map[string]any); party["clientId"] != nil {
			t.Errorf("collaborator received linked client ID: %v", party)
		}
	}
	callAPI(t, a, colleague, http.MethodPatch, path, `{"facts":"越权更新"}`, 403)
	updated := callAPI(t, a, owner, http.MethodPatch, path, `{"cause":"自定义案由","hearingAt":null,"clientId":null,"judgeName":"赵法官"}`, 200)
	if updated["cause"] != "自定义案由" || updated["hearingAt"] != nil || updated["clientId"] != nil || updated["facts"] != detail["facts"] || updated["judgeName"] != "赵法官" {
		t.Fatalf("partial update did not preserve or clear the expected fields: %v", updated)
	}
	selected := callAPI(t, a, owner, http.MethodPost, "/cases", fmt.Sprintf(`{"title":"选择已有客户","clientId":%q}`, clientID), 201)
	if selected["clientId"] != clientID {
		t.Fatalf("existing client not linked: %v", selected)
	}
	callAPI(t, a, owner, http.MethodPatch, path, fmt.Sprintf(`{"clientId":%q}`, clientID), 200)
}

func TestCaseIntakeRejectsInvalidDataAndRollsBack(t *testing.T) {
	a := testAPI(t)
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	foreign := callAPI(t, a, other, http.MethodPost, "/clients", `{"name":"其他账号客户"}`, 201)["id"].(string)
	for _, invalid := range []struct {
		body string
		want int
	}{
		{fmt.Sprintf(`{"title":"非法委托","clientId":%q}`, foreign), 404},
		{fmt.Sprintf(`{"title":"二选一","clientId":%q,"newClient":{"name":"新增客户"}}`, foreign), 400},
		{`{"title":"日期错误","filingDate":"2026-02-30"}`, 400},
		{`{"title":"案类错误","caseCategory":"bad"}`, 400},
		{`{"title":"角色缺失","parties":[{"name":"王五"}]}`, 400},
		{fmt.Sprintf(`{"title":"回滚","newClient":{"name":"不可留存"},"parties":[{"name":"甲","partyRole":"plaintiff","useCaseClient":true},{"name":"乙","partyRole":"defendant","clientId":%q}]}`, foreign), 404},
	} {
		callAPI(t, a, owner, http.MethodPost, "/cases", invalid.body, invalid.want)
	}
	var cases, clients, parties int
	err := a.DB.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM cases),
		(SELECT count(*) FROM clients WHERE owner_id=$1),(SELECT count(*) FROM case_parties)`, owner.ID).Scan(&cases, &clients, &parties)
	if err != nil || cases != 0 || clients != 0 || parties != 0 {
		t.Fatalf("failed creation left data: cases=%d clients=%d parties=%d error=%v", cases, clients, parties, err)
	}
}
