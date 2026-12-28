package httpapi

import (
	"fmt"
	"net/http"
	"testing"
)

func TestNavigation(t *testing.T) {
	a := testAPI(t)
	admin := testUser(t, a, "admin")
	owner := testUser(t, a, "lawyer")
	other := testUser(t, a, "lawyer")
	const personal = "/me/navigation"
	const defaults = "/admin/navigation"
	list := func(user User, path string) []map[string]any {
		t.Helper()
		data := callAPI(t, a, user, http.MethodGet, path, "", 200)
		items := make([]map[string]any, 0)
		for _, value := range data["items"].([]any) {
			items = append(items, value.(map[string]any))
		}
		return items
	}
	assertFirst := func(items []map[string]any, ids ...string) {
		t.Helper()
		if len(items) < len(ids) {
			t.Fatalf("expected at least %d navigation links, got %v", len(ids), items)
		}
		for i, id := range ids {
			if items[i]["id"] != id {
				t.Fatalf("expected navigation %s at %d, got %v", id, i, items)
			}
		}
	}
	find := func(items []map[string]any, id string) map[string]any {
		for _, item := range items {
			if item["id"] == id {
				return item
			}
		}
		return nil
	}

	defaultsBefore := list(admin, defaults)
	if len(defaultsBefore) == 0 {
		t.Fatal("missing initial default links")
	}
	seed := defaultsBefore[0]["id"].(string)
	callAPI(t, a, owner, http.MethodGet, defaults, "", 403)
	callAPI(t, a, owner, http.MethodPost, defaults, `{"title":"不能发布","target":"https://example.org/"}`, 403)
	shared := callAPI(t, a, admin, http.MethodPost, defaults, `{"title":"常用入口","kind":"app","target":"/cases"}`, 201)["id"].(string)
	callAPI(t, a, admin, http.MethodPut, defaults+"/order", fmt.Sprintf(`{"ids":[%q,%q]}`, shared, seed), 204)
	assertFirst(list(owner, personal), shared, seed)
	assertFirst(list(other, personal), shared, seed)
	callAPI(t, a, owner, http.MethodPatch, personal+"/"+shared, `{"title":"不能改公共项"}`, 404)

	private := callAPI(t, a, owner, http.MethodPost, personal, `{"title":"我的网址","target":"https://example.org/legal?q=rule#section"}`, 201)["id"].(string)
	otherLink := callAPI(t, a, other, http.MethodPost, personal, `{"title":"他人的网址","target":"https://example.org/"}`, 201)["id"].(string)
	callAPI(t, a, owner, http.MethodPatch, personal+"/"+private, `{"title":"我的法律工具"}`, 204)
	if link := find(list(owner, personal), private); link["title"] != "我的法律工具" || link["isDefault"] != false {
		t.Fatalf("personal navigation was not updated: %v", link)
	}
	if find(list(other, personal), private) != nil || find(list(admin, defaults), private) != nil {
		t.Fatal("personal navigation was exposed to another account")
	}
	callAPI(t, a, other, http.MethodPatch, personal+"/"+private, `{"title":"越权"}`, 404)
	callAPI(t, a, other, http.MethodDelete, personal+"/"+private, "", 404)
	callAPI(t, a, other, http.MethodPatch, personal+"/"+private+"/preferences", `{"favorite":true}`, 404)
	callAPI(t, a, admin, http.MethodDelete, defaults+"/"+private, "", 404)
	callAPI(t, a, admin, http.MethodPut, defaults+"/order", fmt.Sprintf(`{"ids":[%q]}`, private), 404)

	callAPI(t, a, owner, http.MethodPatch, personal+"/"+shared+"/preferences", `{"favorite":true}`, 204)
	callAPI(t, a, owner, http.MethodPatch, personal+"/"+private+"/preferences", `{"favorite":true}`, 204)
	callAPI(t, a, owner, http.MethodPut, personal+"/order", fmt.Sprintf(`{"ids":[%q,%q]}`, private, shared), 204)
	// callAPI authenticates with a separate access session for each request.
	assertFirst(list(owner, personal+"?favoritesOnly=true"), private, shared)
	assertFirst(list(other, personal), shared, seed)
	callAPI(t, a, owner, http.MethodPut, personal+"/order", fmt.Sprintf(`{"ids":[%q,%q]}`, shared, otherLink), 404)
	callAPI(t, a, owner, http.MethodPut, personal+"/order", fmt.Sprintf(`{"ids":[%q,%q]}`, private, private), 400)
	assertFirst(list(owner, personal), private, shared)

	callAPI(t, a, owner, http.MethodDelete, personal+"/"+shared, "", 204)
	assertFirst(list(other, personal), shared, seed)
	if find(list(owner, personal), shared) != nil || find(list(owner, personal+"?includeHidden=true"), shared)["hidden"] != true {
		t.Fatal("hidden default did not remain recoverable")
	}
	callAPI(t, a, owner, http.MethodPatch, personal+"/"+shared+"/preferences", `{"hidden":false}`, 204)
	assertFirst(list(owner, personal+"?favoritesOnly=true"), private, shared)
	callAPI(t, a, owner, http.MethodPut, personal+"/order", `{"ids":[]}`, 204)
	assertFirst(list(owner, personal), shared, seed)
	callAPI(t, a, admin, http.MethodPatch, defaults+"/"+shared, `{"title":"更新后的入口"}`, 204)
	if item := find(list(owner, personal), shared); item["title"] != "更新后的入口" || item["favorite"] != true {
		t.Fatalf("admin update did not preserve the user's favorite: %v", item)
	}
	callAPI(t, a, admin, http.MethodDelete, defaults+"/"+shared, "", 204)
	callAPI(t, a, owner, http.MethodDelete, personal+"/"+private, "", 204)
	if items := list(owner, personal+"?favoritesOnly=true&includeHidden=true"); len(items) != 0 {
		t.Fatalf("deleted links still appear in favorites: %v", items)
	}

	for _, body := range []string{
		`{"title":"", "target":"https://example.org/"}`,
		`{"title":"网站", "target":"javascript:alert(1)"}`,
		`{"title":"网站", "target":"https://user:pass@example.org/"}`,
		`{"title":"应用页", "kind":"app", "target":"//example.org"}`,
		`{"title":"应用页", "kind":"app", "target":"/a/../b"}`,
	} {
		callAPI(t, a, owner, http.MethodPost, personal, body, 400)
	}
}
