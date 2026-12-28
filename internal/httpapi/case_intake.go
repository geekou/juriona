package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type caseIntakeFields struct {
	CaseNumber              *string         `json:"caseNumber"`
	CourtCaseNumber         *string         `json:"courtCaseNumber"`
	CaseCategory            *string         `json:"caseCategory"`
	ProceedingType          *string         `json:"proceedingType"`
	ClientID                json.RawMessage `json:"clientId"`
	NewClient               *clientInput    `json:"newClient"`
	EngagementDate          dateInput       `json:"engagementDate"`
	RepresentationSide      *string         `json:"representationSide"`
	RepresentationAuthority *string         `json:"representationAuthority"`
	CourtDivision           *string         `json:"courtDivision"`
	CourtAddress            *string         `json:"courtAddress"`
	JudgeName               *string         `json:"judgeName"`
	JudgePhone              *string         `json:"judgePhone"`
	ClerkName               *string         `json:"clerkName"`
	ClerkPhone              *string         `json:"clerkPhone"`
	IntakeDate              dateInput       `json:"intakeDate"`
	FilingDate              dateInput       `json:"filingDate"`
	HearingAt               dateInput       `json:"hearingAt"`
	LimitationDate          dateInput       `json:"limitationDate"`
	Facts                   *string         `json:"facts"`
	Claims                  *string         `json:"claims"`
	DisputeIssues           *string         `json:"disputeIssues"`
	OpposingLawyerName      *string         `json:"opposingLawyerName"`
	OpposingLawFirm         *string         `json:"opposingLawFirm"`
	OpposingLawyerPhone     *string         `json:"opposingLawyerPhone"`
}

type intakePartyInput struct {
	partyInput
	UseCaseClient bool `json:"useCaseClient"`
}

func (input caseIntakeFields) args(w http.ResponseWriter, r *http.Request) (pgx.NamedArgs, *uuid.UUID, bool) {
	if input.CaseCategory != nil && !validCaseOption(caseCategories, *input.CaseCategory) {
		writeError(w, r, http.StatusBadRequest, "INVALID_CASE_CATEGORY", "caseCategory is invalid")
		return nil, nil, false
	}
	if input.ProceedingType != nil && !validCaseOption(caseProceedings, *input.ProceedingType) {
		writeError(w, r, http.StatusBadRequest, "INVALID_PROCEEDING_TYPE", "proceedingType is invalid")
		return nil, nil, false
	}
	args := pgx.NamedArgs{
		"case_number": nullableTrimmed(input.CaseNumber), "court_case_number": nullableTrimmed(input.CourtCaseNumber),
		"category": nullableTrimmed(input.CaseCategory), "proceeding": nullableTrimmed(input.ProceedingType),
		"side": nullableTrimmed(input.RepresentationSide), "authority": nullableTrimmed(input.RepresentationAuthority),
		"division": nullableTrimmed(input.CourtDivision), "court_address": nullableTrimmed(input.CourtAddress),
		"judge_name": nullableTrimmed(input.JudgeName), "judge_phone": nullableTrimmed(input.JudgePhone),
		"clerk_name": nullableTrimmed(input.ClerkName), "clerk_phone": nullableTrimmed(input.ClerkPhone),
		"facts": nullableTrimmed(input.Facts), "claims": nullableTrimmed(input.Claims), "issues": nullableTrimmed(input.DisputeIssues),
		"opposing_name": nullableTrimmed(input.OpposingLawyerName), "opposing_firm": nullableTrimmed(input.OpposingLawFirm),
		"opposing_phone": nullableTrimmed(input.OpposingLawyerPhone),
	}
	for _, field := range []struct {
		key, name string
		input     dateInput
	}{
		{"engagement_date", "engagementDate", input.EngagementDate},
		{"intake_date", "intakeDate", input.IntakeDate},
		{"filing_date", "filingDate", input.FilingDate},
		{"limitation_date", "limitationDate", input.LimitationDate},
	} {
		value, err := parseDate(field.input.value)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DATE", field.name+" must be YYYY-MM-DD")
			return nil, nil, false
		}
		args[field.key] = value
		args["clear_"+field.key] = field.input.clear
	}
	hearing, err := parseTime(input.HearingAt.value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIME", "hearingAt must be an RFC3339 timestamp")
		return nil, nil, false
	}
	args["hearing_at"] = hearing
	args["clear_hearing_at"] = input.HearingAt.clear

	var clientID *uuid.UUID
	if len(input.ClientID) > 0 {
		if err := json.Unmarshal(input.ClientID, &clientID); err != nil || (clientID != nil && *clientID == uuid.Nil) {
			writeError(w, r, http.StatusBadRequest, "INVALID_ID", "clientId must be a valid UUID")
			return nil, nil, false
		}
	}
	if input.NewClient != nil {
		if len(input.ClientID) > 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "send either clientId or newClient")
			return nil, nil, false
		}
		if !input.NewClient.validate(w, r) {
			return nil, nil, false
		}
	}
	args["set_client"] = len(input.ClientID) > 0 || input.NewClient != nil
	return args, clientID, true
}

func requireOwnedCaseClient(w http.ResponseWriter, r *http.Request, tx pgx.Tx, ownerID, clientID uuid.UUID) bool {
	var id uuid.UUID
	err := tx.QueryRow(r.Context(), `SELECT id FROM clients WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL FOR SHARE`, clientID, ownerID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "client not found")
		return false
	}
	if err != nil {
		writeServerError(w, r, err)
		return false
	}
	return true
}

func resolveCaseClient(w http.ResponseWriter, r *http.Request, tx pgx.Tx, ownerID uuid.UUID, existing *uuid.UUID, newClient *clientInput) (*uuid.UUID, bool) {
	if newClient == nil {
		return existing, existing == nil || requireOwnedCaseClient(w, r, tx, ownerID, *existing)
	}
	id, err := insertClient(r.Context(), tx, ownerID, *newClient)
	if err != nil {
		writeServerError(w, r, err)
		return nil, false
	}
	return &id, true
}

func insertCase(ctx context.Context, tx pgx.Tx, args pgx.NamedArgs) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO cases (
		owner_id,title,cause,business_type,stage,court_name,private_notes,
		case_number,court_case_number,case_category,proceeding_type,client_id,
		engagement_date,representation_side,representation_authority,court_division,court_address,
		judge_name,judge_phone,clerk_name,clerk_phone,intake_date,filing_date,hearing_at,limitation_date,
		facts,claims,dispute_issues,opposing_lawyer_name,opposing_law_firm,opposing_lawyer_phone
	) VALUES (
		@owner,@title,@cause,@business,@stage,@court_name,@notes,
		@case_number,@court_case_number,@category,@proceeding,@client_id,
		@engagement_date,@side,@authority,@division,@court_address,
		@judge_name,@judge_phone,@clerk_name,@clerk_phone,@intake_date,@filing_date,@hearing_at,@limitation_date,
		@facts,@claims,@issues,@opposing_name,@opposing_firm,@opposing_phone
	) RETURNING id`, args).Scan(&id)
	return id, err
}

type caseOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

var caseCategories = []caseOption{
	{"civil", "民事"}, {"criminal", "刑事"}, {"administrative", "行政"}, {"arbitration", "仲裁"}, {"non_litigation", "非诉"}, {"other", "其他"},
}

var caseProceedings = []caseOption{
	{"first_instance", "一审"}, {"second_instance", "二审"}, {"retrial", "再审"},
	{"enforcement", "执行"}, {"special_procedure", "特别程序"}, {"arbitration", "仲裁"},
	{"non_litigation", "非诉"}, {"other", "其他"},
}

func validCaseOption(options []caseOption, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	for _, option := range options {
		if option.Value == value {
			return true
		}
	}
	return false
}

func (a *API) caseOptions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"categories": caseCategories, "proceedingTypes": caseProceedings,
		"partyRoles": []caseOption{
			{"plaintiff", "原告"}, {"defendant", "被告"}, {"third_party", "第三人"},
			{"applicant", "申请人"}, {"respondent", "被申请人"}, {"appellant", "上诉人"},
			{"appellee", "被上诉人"}, {"enforcement_applicant", "申请执行人"}, {"person_subject_to_enforcement", "被执行人"},
			{"criminal_defendant", "被告人"}, {"victim", "被害人"}, {"other", "其他"},
		},
		"causes": []string{
			"民间借贷纠纷", "买卖合同纠纷", "建设工程施工合同纠纷", "房屋租赁合同纠纷", "商品房买卖合同纠纷",
			"金融借款合同纠纷", "保证合同纠纷", "物业服务合同纠纷", "服务合同纠纷", "委托合同纠纷",
			"劳动合同纠纷", "劳动争议", "劳务合同纠纷", "离婚纠纷", "抚养纠纷", "法定继承纠纷",
			"机动车交通事故责任纠纷", "医疗损害责任纠纷", "不当得利纠纷", "股权转让纠纷",
			"侵害商标权纠纷", "侵害作品信息网络传播权纠纷", "行政处罚", "行政强制", "确认劳动关系纠纷",
		},
	})
}
