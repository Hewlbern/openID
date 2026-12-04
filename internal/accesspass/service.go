package accesspass

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"solid-go/internal/authn"
	"solid-go/internal/resourcestore"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const statePath = ".openid/access-passes.json"

// Service sells read access to a pod resource.
// The buyer pays OUSD on Tempo. The pod mints a Base NFT to the linked wallet.
// Holding that NFT is the read permission.
type Service struct {
	Store   *resourcestore.Store
	Tokens  *authn.TokenService
	BaseURL string
	Chain   Chain
	Dev     bool

	mu    sync.Mutex
	state disk
}

type disk struct {
	Wallets  map[string]walletLink `json:"wallets"`
	ByAddr   map[string]string     `json:"byAddr"`
	Gates    map[string]Gate       `json:"gates"`
	Passes   []Pass                `json:"passes"`
	UsedTx   map[string]string     `json:"usedTx"`
	Payments map[string]Payment    `json:"payments,omitempty"`
	Owners   map[string]string     `json:"owners,omitempty"`
	NextID   uint64                `json:"nextId,omitempty"`
}

type walletLink struct {
	WebID   string    `json:"webId"`
	Address string    `json:"address"`
	Linked  time.Time `json:"linkedAt"`
}

// Gate is the price of one access NFT for a resource.
type Gate struct {
	Resource   string `json:"resource"`
	OwnerWebID string `json:"ownerWebId"`
	Price      string `json:"price"`
	Payee      string `json:"payee"`
	URI        string `json:"uri"`
}

// Pass is one minted access NFT.
type Pass struct {
	Resource string    `json:"resource"`
	WebID    string    `json:"webId"`
	Payer    string    `json:"payer"`
	TempoTx  string    `json:"tempoTx"`
	BaseTx   string    `json:"baseTx"`
	TokenID  string    `json:"tokenId"`
	URI      string    `json:"uri"`
	MintedAt time.Time `json:"mintedAt"`
}

// New loads persisted gates and passes. chain may be nil; a local ledger is used then.
func New(store *resourcestore.Store, tokens *authn.TokenService, baseURL string, chain Chain) *Service {
	if chain == nil {
		chain = NewLocal()
	}
	s := &Service{
		Store:   store,
		Tokens:  tokens,
		BaseURL: strings.TrimRight(baseURL, "/"),
		Chain:   chain,
		state: disk{
			Wallets: map[string]walletLink{},
			ByAddr:  map[string]string{},
			Gates:   map[string]Gate{},
			UsedTx:  map[string]string{},
		},
	}
	s.load()
	return s
}

// Routes registers /access/ handlers.
func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("/access/", s.serve)
	mux.HandleFunc("/access", s.serve)
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/access")
	path = strings.Trim(path, "/")
	switch {
	case path == "status" && r.Method == http.MethodGet:
		s.writeJSON(w, http.StatusOK, s.publicStatus())
	case path == "wallet" && r.Method == http.MethodPut:
		s.linkWallet(w, r)
	case path == "wallet" && r.Method == http.MethodGet:
		s.getWallet(w, r)
	case path == "gates" && r.Method == http.MethodPut:
		s.putGate(w, r)
	case path == "gates" && r.Method == http.MethodGet:
		s.getGate(w, r)
	case path == "claim" && r.Method == http.MethodPost:
		s.claim(w, r)
	case path == "dev/pay" && r.Method == http.MethodPost:
		s.devPay(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Service) publicStatus() map[string]any {
	nft := ""
	switch rc := s.Chain.(type) {
	case *RPC:
		nft = rc.NFT.Hex()
	case unavailable:
		if rc.nft != (common.Address{}) {
			nft = rc.nft.Hex()
		}
	}
	return map[string]any{
		"mode":         s.Chain.Mode(),
		"tempoChainId": TempoMainnet,
		"baseChainId":  BaseMainnet,
		"ousd":         DefaultOUSD,
		"nft":          nft,
		"decimals":     6,
		"dev":          s.Dev,
	}
}

type walletReq struct {
	Address   string `json:"address"`
	Signature string `json:"signature"`
}

func walletMessage(webID string) []byte {
	return []byte("OpenID\nLink this wallet to " + webID)
}

func (s *Service) linkWallet(w http.ResponseWriter, r *http.Request) {
	webID, ok := s.user(w, r)
	if !ok {
		return
	}
	var req walletReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	addr, err := recoverWallet(webID, req.Address, req.Signature)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if other, taken := s.state.ByAddr[addr]; taken && other != webID {
		http.Error(w, "wallet already linked", http.StatusConflict)
		return
	}
	if prev, ok := s.state.Wallets[webID]; ok {
		delete(s.state.ByAddr, prev.Address)
	}
	s.state.Wallets[webID] = walletLink{WebID: webID, Address: addr, Linked: time.Now().UTC()}
	s.state.ByAddr[addr] = webID
	if err := s.persistLocked(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, s.state.Wallets[webID])
}

func recoverWallet(webID, address, signature string) (string, error) {
	if !common.IsHexAddress(address) {
		return "", errors.New("address required")
	}
	sig := strings.TrimPrefix(strings.TrimSpace(signature), "0x")
	raw, err := decodeHex(sig)
	if err != nil || len(raw) != 65 {
		return "", errors.New("signature required")
	}
	if raw[64] >= 27 {
		raw[64] -= 27
	}
	pub, err := crypto.SigToPub(accounts.TextHash(walletMessage(webID)), raw)
	if err != nil {
		return "", errors.New("bad signature")
	}
	got := crypto.PubkeyToAddress(*pub)
	want := common.HexToAddress(address)
	if got != want {
		return "", errors.New("signature does not match address")
	}
	return strings.ToLower(got.Hex()), nil
}

func (s *Service) getWallet(w http.ResponseWriter, r *http.Request) {
	webID, ok := s.user(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	link, found := s.state.Wallets[webID]
	s.mu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}
	s.writeJSON(w, http.StatusOK, link)
}

type gateReq struct {
	Resource string `json:"resource"`
	Price    string `json:"price"`
	Payee    string `json:"payee"`
}

func (s *Service) putGate(w http.ResponseWriter, r *http.Request) {
	webID, ok := s.user(w, r)
	if !ok {
		return
	}
	var req gateReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	res, err := s.ownedResource(webID, req.Resource)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	price, ok := new(big.Int).SetString(req.Price, 10)
	if !ok || price.Sign() <= 0 {
		http.Error(w, "price must be a positive OUSD amount in base units", http.StatusBadRequest)
		return
	}
	if !common.IsHexAddress(req.Payee) {
		http.Error(w, "payee required", http.StatusBadRequest)
		return
	}
	g := Gate{
		Resource:   res,
		OwnerWebID: webID,
		Price:      price.String(),
		Payee:      strings.ToLower(common.HexToAddress(req.Payee).Hex()),
		URI:        s.resourceURL(res),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Gates[res] = g
	if err := s.persistLocked(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, s.challenge(g))
}

func (s *Service) getGate(w http.ResponseWriter, r *http.Request) {
	res, err := cleanResource(r.URL.Query().Get("resource"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	g, ok := s.state.Gates[res]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.writeJSON(w, http.StatusOK, s.challenge(g))
}

func (s *Service) challenge(g Gate) map[string]any {
	return map[string]any{
		"resource":      g.URI,
		"path":          g.Resource,
		"price":         g.Price,
		"priceCurrency": "OUSD",
		"decimals":      6,
		"payee":         g.Payee,
		"memo":          Memo(g.URI),
		"tempoChainId":  TempoMainnet,
		"ousd":          DefaultOUSD,
		"method":        "tempo",
		"claim":         s.BaseURL + "/access/claim",
	}
}

type claimReq struct {
	Resource string `json:"resource"`
	TempoTx  string `json:"tempoTx"`
}

func (s *Service) claim(w http.ResponseWriter, r *http.Request) {
	webID, ok := s.user(w, r)
	if !ok {
		return
	}
	var req claimReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	res, err := cleanResource(req.Resource)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tx := strings.ToLower(strings.TrimSpace(req.TempoTx))
	if !strings.HasPrefix(tx, "0x") || len(tx) < 4 {
		http.Error(w, "tempoTx required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	g, gated := s.state.Gates[res]
	link, linked := s.state.Wallets[webID]
	_, used := s.state.UsedTx[tx]
	s.mu.Unlock()
	if used {
		http.Error(w, "tempo payment already used", http.StatusConflict)
		return
	}
	if !gated {
		http.Error(w, "resource is not for sale", http.StatusNotFound)
		return
	}
	if !linked {
		http.Error(w, "link a wallet first", http.StatusBadRequest)
		return
	}

	pay, err := s.Chain.TempoPayment(r.Context(), tx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !sameHex(pay.Payee, g.Payee) || !sameHex(pay.Memo, Memo(g.URI)) || !sameHex(pay.Payer, link.Address) {
		http.Error(w, "tempo payment does not match this file", http.StatusBadRequest)
		return
	}
	got, ok := new(big.Int).SetString(pay.Amount, 10)
	want, _ := new(big.Int).SetString(g.Price, 10)
	if !ok || got.Cmp(want) < 0 {
		http.Error(w, "tempo payment is below the price", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	if _, ok := s.state.UsedTx[tx]; ok {
		s.mu.Unlock()
		http.Error(w, "tempo payment already used", http.StatusConflict)
		return
	}
	s.state.UsedTx[tx] = res
	if err := s.persistLocked(); err != nil {
		delete(s.state.UsedTx, tx)
		s.mu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Unlock()

	tokenID, baseTx, err := s.Chain.Mint(r.Context(), link.Address, g.URI)
	if err != nil {
		s.mu.Lock()
		delete(s.state.UsedTx, tx)
		_ = s.persistLocked()
		s.mu.Unlock()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	pass := Pass{
		Resource: res,
		WebID:    webID,
		Payer:    link.Address,
		TempoTx:  tx,
		BaseTx:   baseTx,
		TokenID:  tokenID,
		URI:      g.URI,
		MintedAt: time.Now().UTC(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Passes = append(s.state.Passes, pass)
	if err := s.persistLocked(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, pass)
}

// DecideRead implements the LDP read gate.
// A gated resource is readable by its owner and by the WebID whose linked wallet holds an access NFT.
func (s *Service) DecideRead(ctx context.Context, path, agent string) (gated, allow bool, status int, body []byte, err error) {
	res, err := cleanResource(path)
	if err != nil {
		return false, false, 0, nil, nil
	}
	s.mu.Lock()
	g, ok := s.state.Gates[res]
	var passes []Pass
	var wallet string
	if ok {
		for _, p := range s.state.Passes {
			if p.Resource == res {
				passes = append(passes, p)
			}
		}
		if link, found := s.state.Wallets[agent]; found {
			wallet = link.Address
		}
	}
	s.mu.Unlock()
	if !ok {
		return false, false, 0, nil, nil
	}
	if agent != "" && agent == g.OwnerWebID {
		return true, true, 0, nil, nil
	}
	if wallet != "" {
		for _, p := range passes {
			holder, herr := s.Chain.OwnerOf(ctx, p.TokenID)
			if errors.Is(herr, ErrNotMinted) {
				continue
			}
			if herr != nil {
				return true, false, 0, nil, herr
			}
			if sameHex(holder, wallet) {
				return true, true, 0, nil, nil
			}
		}
	}
	raw, _ := json.Marshal(s.challenge(g))
	return true, false, http.StatusPaymentRequired, raw, nil
}

type devPayReq struct {
	Tx     string `json:"tx"`
	Payer  string `json:"payer"`
	Payee  string `json:"payee"`
	Amount string `json:"amount"`
	Memo   string `json:"memo"`
}

func (s *Service) devPay(w http.ResponseWriter, r *http.Request) {
	if !s.Dev {
		http.NotFound(w, r)
		return
	}
	local, ok := s.Chain.(*Local)
	if !ok {
		http.Error(w, "dev payments are only accepted on the local ledger", http.StatusBadRequest)
		return
	}
	var req devPayReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	local.Seed(Payment{Tx: req.Tx, Payer: req.Payer, Payee: req.Payee, Amount: req.Amount, Memo: req.Memo})
	s.mu.Lock()
	err := s.persistLocked()
	s.mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) user(w http.ResponseWriter, r *http.Request) (string, bool) {
	creds, err := s.Tokens.Extract(r)
	if err != nil || creds == nil || creds.WebID == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="solid"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return "", false
	}
	if creds.IsSpark() {
		http.Error(w, "spark connect token cannot buy or sell access", http.StatusForbidden)
		return "", false
	}
	return creds.WebID, true
}

func (s *Service) ownedResource(webID, resource string) (string, error) {
	res, err := cleanResource(resource)
	if err != nil {
		return "", err
	}
	prefix, ok := podPrefix(s.BaseURL, webID)
	if !ok || !strings.HasPrefix(res, prefix) {
		return "", errors.New("resource is outside your pod")
	}
	return res, nil
}

func (s *Service) resourceURL(path string) string {
	return s.BaseURL + "/" + path
}

func cleanResource(resource string) (string, error) {
	resource = strings.TrimSpace(resource)
	if resource == "" {
		return "", errors.New("resource required")
	}
	if i := strings.Index(resource, "://"); i >= 0 {
		slash := strings.Index(resource[i+3:], "/")
		if slash < 0 {
			return "", errors.New("resource required")
		}
		resource = resource[i+3+slash:]
	}
	resource = strings.TrimPrefix(resource, "/")
	if resource == "" || strings.Contains(resource, "..") || strings.HasPrefix(resource, ".openid/") || strings.HasSuffix(resource, ".acl") {
		return "", errors.New("resource is not for sale")
	}
	return resource, nil
}

func podPrefix(base, webID string) (string, bool) {
	base = strings.TrimRight(base, "/")
	rest, ok := strings.CutPrefix(webID, base+"/")
	if !ok || !strings.HasSuffix(rest, "profile/card#me") {
		return "", false
	}
	handle := strings.Trim(strings.TrimSuffix(rest, "profile/card#me"), "/")
	if handle == "" || strings.Contains(handle, "/") {
		return "", false
	}
	return handle + "/", true
}

func (s *Service) load() {
	res, err := s.Store.Get(context.Background(), statePath)
	if err != nil || res == nil {
		return
	}
	var d disk
	if json.Unmarshal(res.Body, &d) != nil {
		return
	}
	if d.Wallets != nil {
		s.state.Wallets = d.Wallets
	}
	if d.ByAddr != nil {
		s.state.ByAddr = d.ByAddr
	}
	if d.Gates != nil {
		s.state.Gates = d.Gates
	}
	s.state.Passes = d.Passes
	if d.UsedTx != nil {
		s.state.UsedTx = d.UsedTx
	}
	if local, ok := s.Chain.(*Local); ok {
		local.restore(d.Payments, d.Owners, d.NextID)
	}
}

func (s *Service) persistLocked() error {
	d := s.state
	if local, ok := s.Chain.(*Local); ok {
		d.Payments, d.Owners, d.NextID = local.snapshot()
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.Store.Put(context.Background(), statePath, "application/json", raw, "", "")
	return err
}

func (s *Service) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeHex(s string) ([]byte, error) {
	if len(s)%2 == 1 {
		s = "0" + s
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		hi := fromHex(s[i*2])
		lo := fromHex(s[i*2+1])
		if hi < 0 || lo < 0 {
			return nil, errors.New("hex")
		}
		out[i] = byte(hi<<4 | lo)
	}
	return out, nil
}

func fromHex(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	default:
		return -1
	}
}
