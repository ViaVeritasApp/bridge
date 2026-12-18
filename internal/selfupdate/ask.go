package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxAnswer is the most an offer's answer is read of.
const maxAnswer = 64 << 10

// Ask is the release ViaVeritas (at apiURL) offers a bridge running version on
// goos/arch, the API's `GET /bridges/releases/update`: nil when it runs the
// latest already. version "" (no program installed) or a developer's build is
// offered the latest release. The answer is only where to fetch it: Prepare
// takes it only signed with a key compiled into this program.
func Ask(ctx context.Context, apiURL, version, goos, arch string) (*Offer, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(apiURL), "/"))
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, fmt.Errorf("%q isn't an http(s) address", apiURL)
	}
	q := url.Values{"os": {goos}, "arch": {arch}}
	if version != "" {
		q.Set("version", version)
	}
	u := base.JoinPath("bridges", "releases", "update")
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ViaVeritas-Bridge/"+version)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxAnswer {
		return nil, errors.New("its answer is larger than an offer can be")
	}
	if res.StatusCode != http.StatusOK {
		var refusal struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &refusal) == nil && refusal.Message != "" {
			return nil, fmt.Errorf("%s (%s)", refusal.Message, res.Status)
		}
		return nil, fmt.Errorf("it answered %s", res.Status)
	}
	var answer struct {
		Offer *Offer `json:"offer"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("its answer can't be read: %w", err)
	}
	return answer.Offer, nil
}
