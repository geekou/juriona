package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"testing"
)

func TestLegalDocumentTypeFilterBeforePagination(t *testing.T) {
	a := testAPI(t)
	user := testUser(t, a, "lawyer")
	_, err := a.DB.Exec(context.Background(), `
		INSERT INTO legal_documents(title,document_type,published_on,document_number) VALUES
		('检索词：条例','行政法规','2026-01-04','TEST-01'),
		('旧版','法律','2026-01-03','TEST-02'),
		('检索词：法律','法律','2026-01-02','TEST-03'),
		('其他法律','法律','2026-01-01','TEST-04')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, category, query, offset string
		want                          []string
		hasMore                       bool
	}{
		{"no category", "", "", "0", []string{"TEST-01"}, true},
		{"first filtered page", "法律", "", "0", []string{"TEST-02"}, true},
		{"last filtered page", "法律", "", "2", []string{"TEST-04"}, false},
		{"title and category", "法律", "检索词", "0", []string{"TEST-03"}, false},
		{"number from another category", "法律", "TEST-01", "0", []string{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params := url.Values{"documentType": {tt.category}, "q": {tt.query}, "limit": {"1"}, "offset": {tt.offset}}
			result := callAPI(t, a, user, http.MethodGet, "/laws?"+params.Encode(), "", 200)
			items := result["items"].([]any)
			got := make([]string, 0, len(items))
			for _, item := range items {
				got = append(got, item.(map[string]any)["documentNumber"].(string))
			}
			if !reflect.DeepEqual(got, tt.want) || result["hasMore"] != tt.hasMore {
				t.Fatalf("got document numbers %v and hasMore=%v; want %v and hasMore=%v", got, result["hasMore"], tt.want, tt.hasMore)
			}
		})
	}
}
