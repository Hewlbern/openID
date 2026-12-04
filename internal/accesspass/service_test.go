package accesspass

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"solid-go/internal/authn"
	"solid-go/internal/logging"
	"solid-go/internal/resourcestore"
	"solid-go/internal/solid"
	"solid-go/internal/storage"
	"solid-go/internal/wac"

	"crypto/ecdsa"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestTempoPaymentMintsNFTAccess(t *testing.T) {
	dir := t.TempDir()
	fs, err := storage.NewFileStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	store := resourcestore.New(fs, dir)
	tokens := authn.NewTokenService("test-secret")
	base := "http://pod.example"
	local := NewLocal()
	svc := New(store, tokens, base, local)
	ldp := &solid.LDPHandler{
		Store:   store,
		WAC:     wac.NewChecker(store),
		Tokens:  tokens,
		BaseURL: base,
		Logger:  logging.NewBasicLogger(logging.Error),
		Access:  svc,
	}
	mux := http.NewServeMux()
	svc.Routes(mux)
	mux.HandleFunc("/", ldp.ServeHTTP)

	ctx := context.Background()
	if _, err := store.Put(ctx, "ada/note.txt", "text/plain", []byte("secret"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, "ada/free.txt", "text/plain", []byte("open"), "", ""); err != nil {
		t.Fatal(err)
	}

	owner := base + "/ada/profile/card#me"
	buyer := base + "/bea/profile/card#me"
	next := base + "/cy/profile/card#me"
	ownerTok := mustToken(t, tokens, owner)
	buyerTok := mustToken(t, tokens, buyer)
	nextTok := mustToken(t, tokens, next)
	buyerKey := mustKey(t)
	nextKey := mustKey(t)
	buyerAddr := crypto.PubkeyToAddress(buyerKey.PublicKey)
	nextAddr := crypto.PubkeyToAddress(nextKey.PublicKey)
	payee := common.HexToAddress("0x1111111111111111111111111111111111111111")

	putGate(t, mux, ownerTok, "ada/note.txt", "1000000", payee.Hex())

	free := get(t, mux, "/ada/free.txt", "")
	if free.Code != http.StatusOK || free.Body.String() != "open" {
		t.Fatalf("ungated file: %d %s", free.Code, free.Body.String())
	}

	anon := get(t, mux, "/ada/note.txt", "")
	if anon.Code != http.StatusPaymentRequired {
		t.Fatalf("anon want 402, got %d %s", anon.Code, anon.Body.String())
	}
	if !strings.Contains(anon.Body.String(), payee.Hex()) && !strings.Contains(strings.ToLower(anon.Body.String()), strings.ToLower(payee.Hex())) {
		t.Fatalf("challenge missing payee: %s", anon.Body.String())
	}
	var challenge struct {
		Memo string `json:"memo"`
		URI  string `json:"resource"`
	}
	if err := json.Unmarshal(anon.Body.Bytes(), &challenge); err != nil {
		t.Fatal(err)
	}
	if challenge.Memo != Memo(base+"/ada/note.txt") {
		t.Fatalf("memo %s", challenge.Memo)
	}

	ownerGet := get(t, mux, "/ada/note.txt", ownerTok)
	if ownerGet.Code != http.StatusOK || ownerGet.Body.String() != "secret" {
		t.Fatalf("owner read: %d %s", ownerGet.Code, ownerGet.Body.String())
	}

	link(t, mux, buyerTok, buyerAddr, sign(t, buyerKey, walletMessage(buyer)))
	local.Seed(Payment{
		Tx: "0xabc1", Payer: buyerAddr.Hex(), Payee: payee.Hex(),
		Amount: "1", Memo: challenge.Memo,
	})
	short := claim(t, mux, buyerTok, "ada/note.txt", "0xabc1")
	if short.Code != http.StatusBadRequest {
		t.Fatalf("underpaid want 400, got %d %s", short.Code, short.Body.String())
	}

	local.Seed(Payment{
		Tx: "0xabc2", Payer: buyerAddr.Hex(), Payee: payee.Hex(),
		Amount: "1000000", Memo: challenge.Memo,
	})
	bought := claim(t, mux, buyerTok, "ada/note.txt", "0xabc2")
	if bought.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", bought.Code, bought.Body.String())
	}
	var pass Pass
	if err := json.Unmarshal(bought.Body.Bytes(), &pass); err != nil {
		t.Fatal(err)
	}
	if pass.TokenID != "1" {
		t.Fatalf("token %s", pass.TokenID)
	}
	held := get(t, mux, "/ada/note.txt", buyerTok)
	if held.Code != http.StatusOK || held.Body.String() != "secret" {
		t.Fatalf("holder read: %d %s", held.Code, held.Body.String())
	}
	replay := claim(t, mux, buyerTok, "ada/note.txt", "0xabc2")
	if replay.Code != http.StatusConflict {
		t.Fatalf("replay want 409, got %d %s", replay.Code, replay.Body.String())
	}

	if err := local.Transfer(pass.TokenID, nextAddr.Hex()); err != nil {
		t.Fatal(err)
	}
	lost := get(t, mux, "/ada/note.txt", buyerTok)
	if lost.Code != http.StatusPaymentRequired {
		t.Fatalf("after transfer buyer want 402, got %d", lost.Code)
	}
	link(t, mux, nextTok, nextAddr, sign(t, nextKey, walletMessage(next)))
	gained := get(t, mux, "/ada/note.txt", nextTok)
	if gained.Code != http.StatusOK || gained.Body.String() != "secret" {
		t.Fatalf("new holder: %d %s", gained.Code, gained.Body.String())
	}
}

func TestOUSDMemoLog(t *testing.T) {
	ousd := common.HexToAddress(DefaultOUSD)
	topic := crypto.Keccak256Hash([]byte("TransferWithMemo(address,address,uint256,bytes32)"))
	payer := common.HexToAddress("0x2222222222222222222222222222222222222222")
	payee := common.HexToAddress("0x3333333333333333333333333333333333333333")
	memo := common.HexToHash(Memo("http://pod.example/ada/note.txt"))
	lg := &types.Log{
		Address: ousd,
		Topics: []common.Hash{
			topic,
			common.BytesToHash(payer.Bytes()),
			common.BytesToHash(payee.Bytes()),
			memo,
		},
		Data: common.LeftPadBytes(big.NewInt(1000000).Bytes(), 32),
	}
	pay, ok := paymentFromLogs(ousd, topic, "0xabc", []*types.Log{lg})
	if !ok {
		t.Fatal("expected payment")
	}
	if pay.Amount != "1000000" || !sameHex(pay.Payer, payer.Hex()) || !sameHex(pay.Memo, memo.Hex()) {
		t.Fatalf("%+v", pay)
	}
}

func mustToken(t *testing.T, tokens *authn.TokenService, webID string) string {
	t.Helper()
	tok, err := tokens.Issue(webID, "test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func sign(t *testing.T, key *ecdsa.PrivateKey, msg []byte) string {
	t.Helper()
	sig, err := crypto.Sign(accounts.TextHash(msg), key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	return "0x" + common.Bytes2Hex(sig)
}

func putGate(t *testing.T, mux *http.ServeMux, token, resource, price, payee string) {
	t.Helper()
	body := `{"resource":"` + resource + `","price":"` + price + `","payee":"` + payee + `"}`
	req := httptest.NewRequest(http.MethodPut, "/access/gates", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("gate %d %s", rec.Code, rec.Body.String())
	}
}

func link(t *testing.T, mux *http.ServeMux, token string, addr common.Address, sig string) {
	t.Helper()
	body := `{"address":"` + addr.Hex() + `","signature":"` + sig + `"}`
	req := httptest.NewRequest(http.MethodPut, "/access/wallet", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("wallet %d %s", rec.Code, rec.Body.String())
	}
}

func claim(t *testing.T, mux *http.ServeMux, token, resource, tx string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"resource":"` + resource + `","tempoTx":"` + tx + `"}`
	req := httptest.NewRequest(http.MethodPost, "/access/claim", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func get(t *testing.T, mux *http.ServeMux, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}
