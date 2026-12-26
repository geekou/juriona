package httpapi

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type chatSource struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

func officialDeepSeek(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "api.deepseek.com") && u.User == nil
}

func (a *API) chatProviderClient(timeout time.Duration) *http.Client {
	transport := chatHTTPTransport
	if a.chatTransport != nil {
		transport = a.chatTransport
	}
	return &http.Client{Timeout: timeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type chatAnnotation struct {
	Type     string `json:"type"`
	Citation struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Start int    `json:"start_index"`
		End   int    `json:"end_index"`
	} `json:"url_citation"`
}

// DeepSeek gives offsets in Unicode code points, not UTF-8 bytes. Only
// verified citations from provider metadata are numbered for the client.
func annotateChatAnswer(answer string, annotations []chatAnnotation) (string, []chatSource) {
	items := []chatSource{}
	if len(annotations) == 0 {
		return answer, items
	}
	text := []rune(answer)
	byURL := make(map[string]int)
	positions := make(map[int][]int)
	for _, a := range annotations {
		item := a.Citation
		u, err := url.Parse(item.URL)
		if a.Type != "url_citation" || err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || len(item.URL) > 2048 || item.Start < 0 || item.End <= item.Start || item.End > len(text) {
			continue
		}
		number := byURL[item.URL]
		if number == 0 {
			if len(items) == 30 {
				continue
			}
			number = len(items) + 1
			byURL[item.URL] = number
			title := []rune(strings.Join(strings.Fields(strings.ReplaceAll(item.Title, "\x00", "")), " "))
			name := string(title[:min(200, len(title))])
			if name == "" {
				name = u.Hostname()
			}
			items = append(items, chatSource{Number: number, Title: name, URL: item.URL})
		}
		if len(positions[item.End]) < 8 && !slices.Contains(positions[item.End], number) {
			positions[item.End] = append(positions[item.End], number)
		}
	}
	var out strings.Builder
	for i, ch := range text {
		out.WriteRune(ch)
		for _, number := range positions[i+1] {
			out.WriteString(" [" + strconv.Itoa(number) + "]")
		}
	}
	return out.String(), items
}
