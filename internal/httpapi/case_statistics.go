package httpapi

import (
	"net/http"
	"strconv"
	"time"
)

const caseStatisticsTimezone = "Asia/Shanghai"

type yearlyCaseCount struct {
	Year  int   `json:"year"`
	Count int64 `json:"count"`
}

type monthlyCaseCount struct {
	Month int   `json:"month"`
	Count int64 `json:"count"`
}

func (a *API) caseStatistics(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var year int
	if query.Has("year") {
		raw := query.Get("year")
		parsed, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || len(raw) != 4 || parsed == 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_YEAR", "year must be a four-digit year")
			return
		}
		year = int(parsed)
	}

	ctx := r.Context()
	user, _ := currentUser(ctx)
	// Use the same calendar in PostgreSQL for the current year and date buckets,
	// independently of the API process or database session timezone.
	if year == 0 {
		if err := a.DB.QueryRow(ctx, `SELECT extract(year FROM now() AT TIME ZONE $1)::integer`, caseStatisticsTimezone).Scan(&year); err != nil {
			writeServerError(w, r, err)
			return
		}
	}
	rows, err := a.DB.Query(ctx, `
		SELECT extract(year FROM c.created_at AT TIME ZONE $2)::integer,
		       extract(month FROM c.created_at AT TIME ZONE $2)::integer, count(*)
		FROM cases c
		WHERE c.deleted_at IS NULL AND (c.owner_id=$1 OR EXISTS (
			SELECT 1 FROM case_collaborations cc WHERE cc.case_id=c.id AND cc.user_id=$1 AND cc.revoked_at IS NULL
		))
		GROUP BY 1,2 ORDER BY 1,2`, user.ID, caseStatisticsTimezone)
	if err != nil {
		writeServerError(w, r, err)
		return
	}
	defer rows.Close()
	monthly := make([]monthlyCaseCount, time.December)
	for i := range monthly {
		monthly[i].Month = i + 1
	}
	yearly := make([]yearlyCaseCount, 0)
	for rows.Next() {
		var bucketYear, month int
		var count int64
		if err := rows.Scan(&bucketYear, &month, &count); err != nil {
			writeServerError(w, r, err)
			return
		}
		if len(yearly) == 0 || yearly[len(yearly)-1].Year != bucketYear {
			yearly = append(yearly, yearlyCaseCount{Year: bucketYear})
		}
		yearly[len(yearly)-1].Count += count
		if bucketYear == year {
			monthly[month-1].Count = count
		}
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"year": year, "timezone": caseStatisticsTimezone, "yearly": yearly, "monthly": monthly,
	})
}
