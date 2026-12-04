package accesspass

import (
	"context"
	"errors"
	"strings"
	"sync"
)

const (
	// TempoMainnet is the Tempo chain id Taskmarket uses for OUSD.
	TempoMainnet = 4217
	// BaseMainnet is the Base chain id where the access NFT is minted.
	BaseMainnet = 8453
	// DefaultOUSD is the Tempo Open USD token.
	DefaultOUSD = "0x20c0000000000000000000006a37da5c996874be"
)

var (
	// ErrPaymentNotFound means the Tempo transaction is not a recorded payment.
	ErrPaymentNotFound = errors.New("tempo payment not found")
	// ErrNotMinted means the NFT id does not exist.
	ErrNotMinted = errors.New("access nft not minted")
)

// Payment is an OUSD transferWithMemo observed on Tempo.
type Payment struct {
	Tx     string `json:"tx"`
	Payer  string `json:"payer"`
	Payee  string `json:"payee"`
	Amount string `json:"amount"`
	Memo   string `json:"memo"`
}

// Chain verifies Tempo payments and tracks Base access NFTs.
type Chain interface {
	Mode() string
	TempoPayment(ctx context.Context, txHash string) (Payment, error)
	Mint(ctx context.Context, to, tokenURI string) (tokenID, txHash string, err error)
	OwnerOf(ctx context.Context, tokenID string) (string, error)
}

// Local is the in-process ledger used when Tempo and Base are not configured.
type Local struct {
	mu       sync.Mutex
	payments map[string]Payment
	owners   map[string]string
	nextID   uint64
}

// NewLocal returns an empty ledger. Token ids start at 1.
func NewLocal() *Local {
	return &Local{
		payments: map[string]Payment{},
		owners:   map[string]string{},
		nextID:   1,
	}
}

func (l *Local) Mode() string { return "local" }

// Seed records a Tempo payment the next claim can match.
func (l *Local) Seed(p Payment) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p.Tx = strings.ToLower(p.Tx)
	p.Payer = strings.ToLower(p.Payer)
	p.Payee = strings.ToLower(p.Payee)
	p.Memo = strings.ToLower(p.Memo)
	l.payments[p.Tx] = p
}

// Transfer moves a minted NFT, the same way transferFrom does on Base.
func (l *Local) Transfer(tokenID, to string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.owners[tokenID]; !ok {
		return ErrNotMinted
	}
	l.owners[tokenID] = strings.ToLower(to)
	return nil
}

func (l *Local) TempoPayment(_ context.Context, txHash string) (Payment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p, ok := l.payments[strings.ToLower(txHash)]
	if !ok {
		return Payment{}, ErrPaymentNotFound
	}
	return p, nil
}

func (l *Local) Mint(_ context.Context, to, _ string) (string, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := l.nextID
	l.nextID++
	tokenID := u64toa(id)
	l.owners[tokenID] = strings.ToLower(to)
	return tokenID, "local:" + tokenID, nil
}

func (l *Local) OwnerOf(_ context.Context, tokenID string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	o, ok := l.owners[tokenID]
	if !ok {
		return "", ErrNotMinted
	}
	return o, nil
}

func (l *Local) snapshot() (map[string]Payment, map[string]string, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pay := make(map[string]Payment, len(l.payments))
	own := make(map[string]string, len(l.owners))
	for k, v := range l.payments {
		pay[k] = v
	}
	for k, v := range l.owners {
		own[k] = v
	}
	return pay, own, l.nextID
}

func (l *Local) restore(pay map[string]Payment, own map[string]string, next uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if pay != nil {
		l.payments = pay
	}
	if own != nil {
		l.owners = own
	}
	if next > l.nextID {
		l.nextID = next
	}
}

func u64toa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
