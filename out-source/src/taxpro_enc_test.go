package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Mirrors TaxPro's own .NET library (TaxProGST.API): AspEK = AES-ECB-PKCS7-decrypt(key=FromBase64(AspPassword), FromBase64(enc_key));
// asp-secret = Base64(AES-ECB-PKCS7-encrypt(key=AspEK, FromBase64(AspPassword))).
func TestTaxProEncryptedMailSecret(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(rk)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	secret := make([]byte, 32)
	rand.Read(secret)
	ct, _ := rsa.EncryptPKCS1v15(rand.Reader, &rk.PublicKey, secret)
	mail := base64.StdEncoding.EncodeToString(ct)

	sk, err := tpOpenMailSecret(pemText, mail)
	if err != nil || sk != base64.StdEncoding.EncodeToString(secret) {
		t.Fatalf("open mail: %v %q", err, sk)
	}
	sess := make([]byte, 32)
	rand.Read(sess)
	encKey, _ := aesECB(secret, sess, true)
	want, _ := aesECB(sess, secret, true)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aspapi/v1.0/getKey":
			w.Write([]byte(`{"status_cd":"1","enc_key":"` + base64.StdEncoding.EncodeToString(encKey) + `","session_id":"S1","validity_min":360}`))
		default:
			hits++
			if r.Header.Get("asp-secret") != base64.StdEncoding.EncodeToString(want) || r.Header.Get("session-id") != "S1" || r.Header.Get("GSTIN") == "" {
				w.Write([]byte(`{"status_cd":"0","error":{"error_cd":"GSP018","message":"bad asp-secret"}}`))
				return
			}
			w.Write([]byte(`{"status_cd":"1","data":{"gstin":"33AAAAA0000A1Z5","lgnm":"OK"}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("MB_TP_BASE", srv.URL)
	tpEncDrop()
	cr := tpCred{id: "1814153326", pass: "pw", env: "live", secret: sk, key: pemText}
	m, err := tpPublicEnc(cr, "search", "33AAAAA0000A1Z5", "33AAAAA0000A1Z5", "")
	if err != nil {
		t.Fatalf("look-up: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected the first try to be accepted, took %d", hits)
	}
	t.Logf("ok: %v", m)
}
