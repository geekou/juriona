package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type navigationLink struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	Kind      string    `json:"kind"`
	Target    string    `json:"target"`
	IsDefault bool      `json:"isDefault"`
	Favorite  bool      `json:"favorite"`
	Hidden    bool      `json:"hidden"`
}

type navigationInput struct {
	Title  *string `json:"title"`
	Kind   *string `json:"kind"`
	Target *string `json:"target"`
}

type navigationPreferences struct {
	Favorite *bool `json:"favorite"`
	Hidden   *bool `json:"hidden"`
}

var navigationAppPath = regexp.MustCompile(`^/([a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*)?$`)

func (input navigationInput) apply(w http.ResponseWriter, r *http.Request, link *navigationLink) bool {
	if input.Title != nil {
		link.Title = strings.TrimSpace(*input.Title)
	}
	if input.Kind != nil {
		link.Kind = strings.TrimSpace(*input.Kind)
	}
	if input.Target != nil {
		link.Target = strings.TrimSpace(*input.Target)
	}
	if link.Title == "" || utf8.RuneCountInString(link.Title) > 100 || strings.IndexFunc(link.Title, unicode.IsControl) >= 0 {
		writeError(w, r, http.StatusBadRequest, "INVALID_NAVIGATION_TITLE", "title must contain 1 to 100 characters without control characters")
		return false
	}
	if !validNavigationTarget(link.Kind, link.Target) {
		writeError(w, r, http.StatusBadRequest, "INVALID_NAVIGATION_TARGET", "target must be an HTTP(S) URL for web or an absolute app route for app")
		return false
	}
	return true
}

func validNavigationTarget(kind, target string) bool {
	if len(target) > 2048 || strings.Contains(target, `\`) || strings.IndexFunc(target, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return false
	}
	switch kind {
	case "web":
		parsed, err := url.Parse(target)
		return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != "" && parsed.User == nil
	case "app":
		return navigationAppPath.MatchString(target)
	default:
		return false
	}
}

func (a *API) listNavigation(w http.ResponseWriter, r *http.Request) {
	user, _ := currentUser(r.Context())
	includeHidden := r.URL.Query().Get("includeHidden") == "true"
	favoritesOnly := r.URL.Query().Get("favoritesOnly") == "true"
	rows, err := a.DB.Query(r.Context(), `
		SELECT n.id,n.title,n.kind,n.target,n.owner_id IS NULL,coalesce(p.favorite,false),coalesce(p.hidden,false)
		FROM navigation_links n LEFT JOIN navigation_preferences p ON p.link_id=n.id AND p.user_id=$1
		WHERE (n.owner_id IS NULL OR n.owner_id=$1) AND ($2 OR NOT coalesce(p.hidden,false)) AND (NOT $3 OR p.favorite)
		ORDER BY p.position NULLS LAST,(n.owner_id IS NOT NULL),n.position NULLS LAST,n.created_at,n.id`, user.ID, includeHidden, favoritesOnly)
	writeNavigationList(w, r, rows, err)
}

func (a *API) listDefaultNavigation(w http.ResponseWriter, r *http.Request) {
	rows, err := a.DB.Query(r.Context(), `SELECT id,title,kind,target,true,false,false FROM navigation_links
		WHERE owner_id IS NULL ORDER BY position NULLS LAST,created_at,id`)
	writeNavigationList(w, r, rows, err)
}

func writeNavigationList(w http.ResponseWriter, r *http.Request, rows pgx.Rows, err error) {
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]navigationLink, 0)
	for rows.Next() {
		var link navigationLink
		if err := rows.Scan(&link.ID, &link.Title, &link.Kind, &link.Target, &link.IsDefault, &link.Favorite, &link.Hidden); err != nil {
			writeServerError(w, r, err)
			return
		}
		items = append(items, link)
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func navigationOwner(user User, shared bool) *uuid.UUID {
	if shared {
		return nil
	}
	return &user.ID
}

func (a *API) createNavigation(shared bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input navigationInput
		if err := decodeJSON(r, &input); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid navigation body")
			return
		}
		link := navigationLink{IsDefault: shared, Kind: "web"}
		if !input.apply(w, r, &link) {
			return
		}
		ctx := r.Context()
		user, _ := currentUser(ctx)
		err := a.DB.QueryRow(ctx, `INSERT INTO navigation_links(owner_id,title,kind,target) VALUES($1,$2,$3,$4) RETURNING id`,
			navigationOwner(user, shared), link.Title, link.Kind, link.Target).Scan(&link.ID)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		if shared {
			a.audit(ctx, &user.ID, "create", "default_navigation", &link.ID, nil)
		}
		writeJSON(w, http.StatusCreated, link)
	}
}

func (a *API) updateNavigation(shared bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUUIDParam(r, "linkID")
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid navigation id")
			return
		}
		var input navigationInput
		if err := decodeJSON(r, &input); err != nil || (input.Title == nil && input.Kind == nil && input.Target == nil) {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "provide a title, kind or target")
			return
		}
		ctx := r.Context()
		user, _ := currentUser(ctx)
		tx, err := a.DB.Begin(ctx)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		defer tx.Rollback(ctx)
		link := navigationLink{ID: id, IsDefault: shared}
		err = tx.QueryRow(ctx, `SELECT title,kind,target FROM navigation_links WHERE id=$1 AND owner_id IS NOT DISTINCT FROM $2 FOR NO KEY UPDATE`,
			id, navigationOwner(user, shared)).Scan(&link.Title, &link.Kind, &link.Target)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "navigation link not found")
			return
		}
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		if !input.apply(w, r, &link) {
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE navigation_links SET title=$2,kind=$3,target=$4 WHERE id=$1`, id, link.Title, link.Kind, link.Target); err != nil {
			writeServerError(w, r, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		if shared {
			a.audit(ctx, &user.ID, "update", "default_navigation", &id, nil)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) deleteNavigation(shared bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUUIDParam(r, "linkID")
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid navigation id")
			return
		}
		ctx := r.Context()
		user, _ := currentUser(ctx)
		result, err := a.DB.Exec(ctx, `DELETE FROM navigation_links WHERE id=$1 AND owner_id IS NOT DISTINCT FROM $2`, id, navigationOwner(user, shared))
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		if result.RowsAffected() == 0 {
			if shared {
				writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "navigation link not found")
				return
			}
			hidden := true
			if !a.saveNavigationPreferences(w, r, user.ID, id, navigationPreferences{Hidden: &hidden}, true) {
				return
			}
		}
		if shared {
			a.audit(ctx, &user.ID, "delete", "default_navigation", &id, nil)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) updateNavigationPreferences(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUIDParam(r, "linkID")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid navigation id")
		return
	}
	var input navigationPreferences
	if err := decodeJSON(r, &input); err != nil || (input.Favorite == nil && input.Hidden == nil) {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "provide favorite or hidden")
		return
	}
	user, _ := currentUser(r.Context())
	if a.saveNavigationPreferences(w, r, user.ID, id, input, false) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) saveNavigationPreferences(w http.ResponseWriter, r *http.Request, userID, linkID uuid.UUID, input navigationPreferences, defaultOnly bool) bool {
	result, err := a.DB.Exec(r.Context(), `
		INSERT INTO navigation_preferences(user_id,link_id,favorite,hidden)
		SELECT $1,id,coalesce($3,false),coalesce($4,false) FROM navigation_links
		WHERE id=$2 AND (owner_id IS NULL OR (NOT $5 AND owner_id=$1)) FOR KEY SHARE
		ON CONFLICT(user_id,link_id) DO UPDATE SET
		favorite=coalesce($3,navigation_preferences.favorite),hidden=coalesce($4,navigation_preferences.hidden)`,
		userID, linkID, input.Favorite, input.Hidden, defaultOnly)
	if err != nil {
		writeServerError(w, r, err)
		return false
	}
	if result.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "navigation link not found")
		return false
	}
	return true
}

func (a *API) reorderNavigation(shared bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			IDs []uuid.UUID `json:"ids"`
		}
		if err := decodeJSON(r, &input); err != nil || input.IDs == nil || len(input.IDs) > 1000 {
			writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "ids must be an array of up to 1000 navigation ids")
			return
		}
		seen := make(map[uuid.UUID]bool, len(input.IDs))
		for _, id := range input.IDs {
			if id == uuid.Nil || seen[id] {
				writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "ids must be nonzero and unique")
				return
			}
			seen[id] = true
		}
		ctx := r.Context()
		user, _ := currentUser(ctx)
		tx, err := a.DB.Begin(ctx)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		defer tx.Rollback(ctx)
		owner := navigationOwner(user, shared)
		lockKey := "juriona.navigation.order.default"
		if owner != nil {
			lockKey = "juriona.navigation.order." + owner.String()
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
			writeServerError(w, r, err)
			return
		}
		// Hold parent links through the reorder so a concurrent delete cannot
		// invalidate a preference row between validation and insertion.
		var count int
		err = tx.QueryRow(ctx, `SELECT count(*) FROM (
			SELECT id FROM navigation_links WHERE id=ANY($1::uuid[]) AND (owner_id IS NULL OR owner_id=$2)
			ORDER BY id FOR KEY SHARE
		) matched`, input.IDs, owner).Scan(&count)
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		if count != len(input.IDs) {
			writeError(w, r, http.StatusNotFound, "RESOURCE_NOT_FOUND", "one or more navigation links were not found")
			return
		}
		if shared {
			_, err = tx.Exec(ctx, `UPDATE navigation_links n SET position=array_position($1::uuid[],n.id)
				WHERE owner_id IS NULL AND (position IS NOT NULL OR id=ANY($1::uuid[]))`, input.IDs)
		} else {
			err = reorderPersonalNavigation(ctx, tx, user.ID, input.IDs)
		}
		if err != nil {
			writeServerError(w, r, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeServerError(w, r, err)
			return
		}
		if shared {
			a.audit(ctx, &user.ID, "reorder", "default_navigation", nil, nil)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func reorderPersonalNavigation(ctx context.Context, tx pgx.Tx, userID uuid.UUID, ids []uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE navigation_preferences SET position=NULL
		WHERE user_id=$1 AND position IS NOT NULL AND NOT (link_id=ANY($2::uuid[]))`, userID, ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO navigation_preferences(user_id,link_id,position)
		SELECT $1,id,position::integer FROM unnest($2::uuid[]) WITH ORDINALITY AS requested(id,position)
		ON CONFLICT(user_id,link_id) DO UPDATE SET position=EXCLUDED.position`, userID, ids)
	return err
}
