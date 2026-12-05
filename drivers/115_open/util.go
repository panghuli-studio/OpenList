package _115_open

import (
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"
	"resty.dev/v3"
)

// Limits for one 115 Open API call. File data goes to OSS through another client, so
// these never cover an upload. Normal calls finish in a few seconds (whole WebDAV
// requests that make several of them took at most 7.2 s on home-lab-test); without a
// limit a stalled connection held a WebDAV GET until the client gave up after 10 min.
var (
	apiTimeout               = 60 * time.Second
	apiResponseHeaderTimeout = 30 * time.Second
)

func newAPIClient() *resty.Client {
	rc := resty.NewWithTransportSettings(&resty.TransportSettings{
		ResponseHeaderTimeout: apiResponseHeaderTimeout,
	})
	// http.Client.Timeout instead of resty's SetTimeout: resty drops its own timeout
	// when the request context already has a deadline.
	rc.Client().Timeout = apiTimeout
	rc.OnError(func(req *resty.Request, err error) {
		log.Warnf("115 open: %s %s failed after %s: %v",
			req.Method, apiEndpoint(req.URL), time.Since(req.Time).Round(time.Millisecond), err)
	})
	return rc
}

// apiEndpoint drops the query, which can carry file and folder IDs, from a request URL.
func apiEndpoint(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Scheme + "://" + u.Host + u.Path
}

func ParseInt64(v json.Number) (int64, error) {
	i, err := v.Int64()
	if err == nil {
		return i, nil
	}
	f, e1 := v.Float64()
	if e1 == nil {
		return int64(f), nil
	}
	return int64(0), err
}

func parseTime(value string) int64 {
	timestamp, _ := strconv.ParseInt(value, 10, 64)
	return timestamp
}
