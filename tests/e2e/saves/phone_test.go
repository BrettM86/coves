//go:build e2e && phone

package saves

import (
	"crypto/rand"
	"os"
	"testing"

	"Coves/tests/testkit"
)

// Only scripts/phone-saves.sh runs this long-lived, disposable fixture.
func TestPhoneSaves(t *testing.T) {
	if os.Getenv("SERVER_DID") != "did:web:saves.local.coves.dev" {
		t.Fatal("requires the phone namespace")
	}
	f := newDeliveryFixture(t)
	f.checkWrites(t)
	if t.Failed() {
		return
	}
	pkce := testkit.NewMobilePKCE(t)
	link := f.reader.MobileSignIn(t, f.account, pkce)
	session, err := f.reader.RedeemMobileCodeE(t.Context(), link.Query().Get("code"), pkce.Verifier)
	if err != nil || session.DID != f.owner || session.SealedToken == "" {
		t.Fatal("mobile OAuth code exchange failed")
	}
	// Leave both accounts untouched so first sign-in exercises onboarding.
	pds := testkit.NewPDS(t)
	for _, client := range []string{"web", "phone"} {
		account := pds.CreateAccount(t, testkit.WithHandlePrefix(client), testkit.WithPassword(rand.Text()))
		if err := os.WriteFile("/tmp/"+client+"-account", []byte(account.Handle+"\n"+account.Password+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("phone fixture ready")
	if err := f.server.Wait(); err != nil {
		t.Fatal(err)
	}
	f.server = nil
}
