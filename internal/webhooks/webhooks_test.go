package webhooks

import (
	"testing"
	"time"
)

// The example from the Standard Webhooks reference libraries, so signing matches other implementations.
func TestSignMatchesTheReferenceVector(t *testing.T) {
	const secret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	h, err := Sign(secret, "msg_p5jXN8AQM9LWM0D4loKWxJek", []byte(`{"test": 2432232314}`), time.Unix(1614265330, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Get("webhook-signature"); got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatalf("signature %s", got)
	}
}

func TestKeyRejectsShortAndMalformedSecrets(t *testing.T) {
	for _, s := range []string{"", "secret", "whsec_AAAA", "whsec_!!!"} {
		if _, err := Key(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
