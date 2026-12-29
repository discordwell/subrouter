package accounts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"time"
)

// A provider rotates a refresh token on use: once it has accepted the old one,
// the only live one is in the answer on its way. A caller that left, a probe
// that hung up or an Esc in the terminal, used to end that read too, and only a
// new sign-in brought the account back.
//
// Until the request is on its way nothing is spent, and a network that is gone
// must not hold the account for long. After that the answer is waited for past
// the point where a provider's own edge gives up. With the write of the login
// that stays under the two minutes that a worker told to leave has.
var (
	exchangeReach  = 30 * time.Second
	exchangeAnswer = 100 * time.Second
)

// Exchange sends the request that spends a refresh token and reads the answer,
// whether its caller waits or not. A shorter limit of the client's own does not
// count.
func Exchange(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	clock := time.AfterFunc(exchangeReach, cancel)
	defer clock.Stop()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { clock.Reset(exchangeAnswer) },
	})
	res, err := Patient(client).Do(req.WithContext(ctx))
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return res, body, err
}

// UsagePageTimeout is how long a provider may take over a page about an account's usage or
// saved resets, whoever asks. It outlasts a slow evening: nobody goes by a page that was given
// up, and a saved reset can then end unused. Who waits for one may leave earlier.
const UsagePageTimeout = 30 * time.Second

// Patient is client without a limit of its own, for a request whose context has the one that
// counts.
func Patient(client *http.Client) *http.Client {
	if client == nil {
		return nil
	}
	patient := *client
	patient.Timeout = 0
	return &patient
}
