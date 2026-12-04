package accesspass

import (
	"context"
	"errors"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// RPC checks Tempo OUSD receipts and mints AccessPass NFTs on Base.
type RPC struct {
	Tempo     *ethclient.Client
	Base      *ethclient.Client
	OUSD      common.Address
	NFT       common.Address
	Key       string
	BaseChain *big.Int
	memoTopic common.Hash
	xferTopic common.Hash
}

// ChainFromEnv returns a Tempo/Base client when the mint key and both RPCs are set.
// Otherwise it returns a local ledger.
func ChainFromEnv() Chain {
	tempoURL := os.Getenv("TEMPO_RPC_URL")
	baseURL := os.Getenv("BASE_RPC_URL")
	nft := os.Getenv("BASE_NFT_ADDRESS")
	key := os.Getenv("BASE_MINTER_KEY")
	if tempoURL == "" || baseURL == "" || nft == "" || key == "" {
		return NewLocal()
	}
	ousd := os.Getenv("TEMPO_OUSD_ADDRESS")
	if ousd == "" {
		ousd = DefaultOUSD
	}
	chainID := big.NewInt(BaseMainnet)
	if v := os.Getenv("BASE_CHAIN_ID"); v != "" {
		if n, ok := new(big.Int).SetString(v, 10); ok {
			chainID = n
		}
	}
	c, err := Dial(tempoURL, baseURL, ousd, nft, key, chainID)
	if err != nil {
		return unavailable{err: err, nft: common.HexToAddress(nft)}
	}
	return c
}

// unavailable keeps the server off the local ledger when Tempo was configured but the RPC dial failed.
type unavailable struct {
	err error
	nft common.Address
}

func (u unavailable) Mode() string { return "tempo" }
func (u unavailable) TempoPayment(context.Context, string) (Payment, error) {
	return Payment{}, u.err
}
func (u unavailable) Mint(context.Context, string, string) (string, string, error) {
	return "", "", u.err
}
func (u unavailable) OwnerOf(context.Context, string) (string, error) { return "", u.err }

// Dial connects to Tempo and Base.
func Dial(tempoURL, baseURL, ousd, nft, minterKey string, baseChain *big.Int) (*RPC, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tempo, err := ethclient.DialContext(ctx, tempoURL)
	if err != nil {
		return nil, err
	}
	base, err := ethclient.DialContext(ctx, baseURL)
	if err != nil {
		tempo.Close()
		return nil, err
	}
	return &RPC{
		Tempo:     tempo,
		Base:      base,
		OUSD:      common.HexToAddress(ousd),
		NFT:       common.HexToAddress(nft),
		Key:       strings.TrimPrefix(minterKey, "0x"),
		BaseChain: baseChain,
		memoTopic: crypto.Keccak256Hash([]byte("TransferWithMemo(address,address,uint256,bytes32)")),
		xferTopic: crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")),
	}, nil
}

func (c *RPC) Mode() string { return "tempo" }

func (c *RPC) TempoPayment(ctx context.Context, txHash string) (Payment, error) {
	receipt, err := c.Tempo.TransactionReceipt(ctx, common.HexToHash(txHash))
	if err != nil {
		return Payment{}, ErrPaymentNotFound
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return Payment{}, errors.New("tempo payment failed")
	}
	pay, ok := paymentFromLogs(c.OUSD, c.memoTopic, txHash, receipt.Logs)
	if !ok {
		return Payment{}, errors.New("tempo payment has no OUSD memo")
	}
	return pay, nil
}

func paymentFromLogs(ousd common.Address, memoTopic common.Hash, txHash string, logs []*types.Log) (Payment, bool) {
	for _, lg := range logs {
		if lg.Address != ousd || len(lg.Topics) < 4 || lg.Topics[0] != memoTopic || len(lg.Data) < 32 {
			continue
		}
		amount := new(big.Int).SetBytes(lg.Data[:32])
		return Payment{
			Tx:     strings.ToLower(txHash),
			Payer:  strings.ToLower(common.BytesToAddress(lg.Topics[1].Bytes()).Hex()),
			Payee:  strings.ToLower(common.BytesToAddress(lg.Topics[2].Bytes()).Hex()),
			Amount: amount.String(),
			Memo:   strings.ToLower(lg.Topics[3].Hex()),
		}, true
	}
	return Payment{}, false
}

func (c *RPC) Mint(ctx context.Context, to, tokenURI string) (string, string, error) {
	key, err := crypto.HexToECDSA(c.Key)
	if err != nil {
		return "", "", err
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	parsed, err := abi.JSON(strings.NewReader(`[{"inputs":[{"name":"to","type":"address"},{"name":"uri","type":"string"}],"name":"mint","outputs":[{"name":"id","type":"uint256"}],"stateMutability":"nonpayable","type":"function"}]`))
	if err != nil {
		return "", "", err
	}
	data, err := parsed.Pack("mint", common.HexToAddress(to), tokenURI)
	if err != nil {
		return "", "", err
	}
	nonce, err := c.Base.PendingNonceAt(ctx, from)
	if err != nil {
		return "", "", err
	}
	tip, err := c.Base.SuggestGasTipCap(ctx)
	if err != nil {
		return "", "", err
	}
	head, err := c.Base.HeaderByNumber(ctx, nil)
	if err != nil {
		return "", "", err
	}
	maxFee := new(big.Int).Add(tip, tip)
	if head.BaseFee != nil {
		maxFee = new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tip)
	}
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   c.BaseChain,
		Nonce:     nonce,
		GasTipCap: tip,
		GasFeeCap: maxFee,
		Gas:       250000,
		To:        &c.NFT,
		Value:     big.NewInt(0),
		Data:      data,
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(c.BaseChain), key)
	if err != nil {
		return "", "", err
	}
	if err := c.Base.SendTransaction(ctx, signed); err != nil {
		return "", "", err
	}
	receipt, err := waitReceipt(ctx, c.Base, signed.Hash())
	if err != nil {
		return "", "", err
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return "", "", errors.New("base mint failed")
	}
	for _, lg := range receipt.Logs {
		if lg.Address == c.NFT && len(lg.Topics) == 4 && lg.Topics[0] == c.xferTopic {
			id := new(big.Int).SetBytes(lg.Topics[3].Bytes())
			return id.String(), signed.Hash().Hex(), nil
		}
	}
	return "", "", errors.New("base mint receipt has no token id")
}

func (c *RPC) OwnerOf(ctx context.Context, tokenID string) (string, error) {
	parsed, err := abi.JSON(strings.NewReader(`[{"inputs":[{"name":"id","type":"uint256"}],"name":"ownerOf","outputs":[{"name":"","type":"address"}],"stateMutability":"view","type":"function"}]`))
	if err != nil {
		return "", err
	}
	id, ok := new(big.Int).SetString(tokenID, 10)
	if !ok {
		return "", ErrNotMinted
	}
	data, err := parsed.Pack("ownerOf", id)
	if err != nil {
		return "", err
	}
	out, err := c.Base.CallContract(ctx, ethereum.CallMsg{To: &c.NFT, Data: data}, nil)
	if err != nil {
		return "", ErrNotMinted
	}
	vals, err := parsed.Unpack("ownerOf", out)
	if err != nil || len(vals) != 1 {
		return "", ErrNotMinted
	}
	addr, ok := vals[0].(common.Address)
	if !ok || addr == (common.Address{}) {
		return "", ErrNotMinted
	}
	return strings.ToLower(addr.Hex()), nil
}

func waitReceipt(ctx context.Context, c *ethclient.Client, hash common.Hash) (*types.Receipt, error) {
	deadline, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		receipt, err := c.TransactionReceipt(deadline, hash)
		if err == nil && receipt != nil {
			return receipt, nil
		}
		select {
		case <-deadline.Done():
			return nil, errors.New("base mint was not confirmed")
		case <-time.After(time.Second):
		}
	}
}
