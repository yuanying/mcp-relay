package relay

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var errTooLarge = errors.New("body too large")

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, err
}

func exchange(client *http.Client, req *http.Request, out any) error {
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		return errors.New("authorization request failed")
	}
	if out == nil {
		return nil
	}
	data, err := readBounded(res.Body, 1<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
