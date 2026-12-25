package skift

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync/atomic"

	"connectrpc.com/connect"
	connectv2 "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
)

// skift.v1's generated client is built on connect v2. mill's own mill.v1 is
// on v1, and everything in the mill that classifies a failure reads v1's
// codes, so a skift failure is translated here, where it arrives, and nothing
// above this package has to know which of the two it came from. A missed
// translation would not fail to compile: v1's CodeOf reads a v2 error as
// unknown.

// connection is skift's service at baseURL, reached over httpClient.
func connection(httpClient connecthttp.HTTPClient, baseURL string) *connectv2.Client {
	return connectv2.NewClient(connecthttp.NewTransport(listening{httpClient}, baseURL), translating)
}

// answeredKey is where a call's context holds the flag [listening] raises
// when skift answered that call with an error of its own.
type answeredKey struct{}

// listening notes which calls were answered with a Connect error: an error
// status with a JSON body. connect marks a failure remote whether skift sent
// it or the transport produced it, so only the response can tell them apart.
type listening struct{ next connecthttp.HTTPClient }

func (l listening) Do(req *http.Request) (*http.Response, error) {
	resp, err := l.next.Do(req)
	answered, ok := req.Context().Value(answeredKey{}).(*atomic.Bool)
	if err == nil && ok && resp.StatusCode != http.StatusOK {
		if kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); kind == "application/json" {
			answered.Store(true)
		}
	}
	return resp, err
}

// translating is the client interceptor that hands every failure of a call
// to translate.
func translating(next connectv2.ClientFunc) connectv2.ClientFunc {
	return func(ctx context.Context, spec connectv2.Spec) (connectv2.ClientStream, error) {
		answered := new(atomic.Bool)
		stream, err := next(context.WithValue(ctx, answeredKey{}, answered), spec)
		if err != nil {
			return nil, translate(err, answered)
		}
		return translatedStream{stream, answered}, nil
	}
}

type translatedStream struct {
	connectv2.ClientStream
	answered *atomic.Bool
}

func (s translatedStream) SendHeaders() error {
	return translate(s.ClientStream.SendHeaders(), s.answered)
}
func (s translatedStream) Send(msg any) error {
	return translate(s.ClientStream.Send(msg), s.answered)
}
func (s translatedStream) CloseSend() error {
	return translate(s.ClientStream.CloseSend(), s.answered)
}
func (s translatedStream) Receive(msg any) error {
	return translate(s.ClientStream.Receive(msg), s.answered)
}
func (s translatedStream) Close() error {
	return translate(s.ClientStream.Close(), s.answered)
}

// translate is err as a connect v1 error with the same code and message, its
// cause still reachable by errors.Is. The end of a stream is not a failure
// and passes through.
func translate(err error, answered *atomic.Bool) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}
	var wire *connectv2.Error
	switch {
	case errors.As(err, &wire):
		code, cause := connect.Code(wire.Code()), translated{message: wire.Message(), cause: err}
		// Whether skift said this, or the call never got an answer from it,
		// is what tells a caller to check the address.
		if answered.Load() {
			return connect.NewWireError(code, cause)
		}
		return connect.NewError(code, cause)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	default:
		return err
	}
}

// translated is the v2 error under its v1 form: it says what skift said and
// unwraps to what it carried.
type translated struct {
	message string
	cause   error
}

func (t translated) Error() string { return t.message }
func (t translated) Unwrap() error { return t.cause }
