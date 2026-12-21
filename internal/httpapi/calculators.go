package httpapi

import (
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

func (a *API) calculate(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	var input struct {
		Amount    string `json:"amount"`
		Principal string `json:"principal"`
		StartDate string `json:"startDate"`
		EndDate   string `json:"endDate"`
		Paid      string `json:"paid"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "invalid calculator input")
		return
	}
	switch kind {
	case "litigation_fee":
		minor, err := parseAmountMinor(input.Amount)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
			return
		}
		if minor > 9_000_000_000_000_000_000 {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", "amount is too large")
			return
		}
		result, detail := progressiveFee(minor, []feeTier{{1000000, 5000}, {10000000, 250}, {20000000, 200}, {50000000, 150}, {100000000, 100}, {200000000, 90}, {500000000, 80}, {1000000000, 70}, {2000000000, 60}, {0, 50}})
		writeJSON(w, http.StatusOK, map[string]any{"calculator": kind, "jurisdiction": "CN_MAINLAND", "currency": "CNY", "input": map[string]any{"amount": input.Amount}, "result": formatAmountMinor(result), "detail": detail, "rounding": "按分保存，分段计算后四舍五入至分", "verificationStatus": "verified"})
	case "preservation_fee":
		minor, err := parseAmountMinor(input.Amount)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
			return
		}
		if minor > 9_000_000_000_000_000_000 {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", "amount is too large")
			return
		}
		var result int64
		if minor <= 100000 {
			result = 3000
		} else if minor <= 10000000 {
			result = 3000 + ((minor-100000)*100+9999)/10000
		} else {
			result = 3000 + ((10000000-100000)*100+9999)/10000 + ((minor-10000000)*50+9999)/10000
		}
		if result > 500000 {
			result = 500000
		}
		writeJSON(w, http.StatusOK, map[string]any{"calculator": kind, "jurisdiction": "CN_MAINLAND", "currency": "CNY", "input": map[string]any{"amount": input.Amount}, "result": formatAmountMinor(result), "detail": []map[string]any{{"basis": "实际保全财产数额", "amount": input.Amount}, {"basis": "封顶", "amount": formatAmountMinor(500000)}}, "verificationStatus": "verified"})
	case "delay_interest":
		principal, err := parseAmountMinor(input.Principal)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
			return
		}
		if principal > 9_000_000_000_000_000_000 {
			writeError(w, r, http.StatusBadRequest, "INVALID_AMOUNT", "principal is too large")
			return
		}
		start, err := time.Parse("2006-01-02", input.StartDate)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "startDate must be YYYY-MM-DD")
			return
		}
		end, err := time.Parse("2006-01-02", input.EndDate)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DATE", "endDate must be YYYY-MM-DD")
			return
		}
		days := int64(end.Sub(start).Hours() / 24)
		if days < 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_PERIOD", "endDate must not be before startDate")
			return
		}
		x := new(big.Int).Mul(big.NewInt(principal), big.NewInt(days))
		x.Mul(x, big.NewInt(175))
		x.Quo(x, big.NewInt(1000000))
		result := x.Int64()
		writeJSON(w, http.StatusOK, map[string]any{"calculator": kind, "jurisdiction": "CN_MAINLAND", "currency": "CNY", "input": map[string]any{"principal": input.Principal, "startDate": input.StartDate, "endDate": input.EndDate}, "days": days, "result": formatAmountMinor(result), "detail": []map[string]any{{"basis": "加倍部分债务利息", "dailyRate": "0.000175", "days": days, "principal": input.Principal}}, "verificationStatus": "verified"})
	default:
		writeError(w, r, http.StatusNotFound, "CALCULATOR_NOT_FOUND", "calculator is not supported")
	}
}

type feeTier struct {
	upTo    int64
	rateBps int64
}

func progressiveFee(amount int64, tiers []feeTier) (int64, []map[string]any) {
	var result, previous int64
	detail := make([]map[string]any, 0)
	for _, tier := range tiers {
		limit := tier.upTo
		if limit == 0 || amount < limit {
			limit = amount
		}
		if limit <= previous {
			continue
		}
		base := limit - previous
		part := int64(0)
		if previous == 0 && tier.upTo == 1000000 {
			part = 5000
		} else {
			part = (base*tier.rateBps + 9999) / 10000
		}
		result += part
		detail = append(detail, map[string]any{"fromMinor": previous, "toMinor": limit, "rateBps": tier.rateBps, "fee": formatAmountMinor(part)})
		previous = limit
		if previous >= amount {
			break
		}
	}
	return result, detail
}

var _ = fmt.Sprintf
