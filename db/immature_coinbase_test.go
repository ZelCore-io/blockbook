//go:build unittest

package db

import (
	"math/big"
	"os"
	"reflect"
	"testing"

	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/tests/dbtestdata"
)

func immatureTestParser() *testBitcoinParser {
	return &testBitcoinParser{
		BitcoinParser: btc.NewBitcoinParser(btc.GetChainParams("test"), &btc.Configuration{BlockAddressesToKeep: 3, MinimumCoinbaseConfirmations: 2}),
	}
}

func checkImmature(t *testing.T, d *RocksDB, step string, want *big.Int) {
	t.Helper()
	got, err := d.GetImmatureCoinbaseBalance(addressToAddrDesc(dbtestdata.AddrA, d.chainParser))
	if err != nil {
		t.Fatal(step, err)
	}
	if got.Cmp(want) != 0 {
		t.Fatalf("%s: immature %v, want %v", step, got, want)
	}
}

// emptyBlock3 follows the test block 2 and matures its coinbase
func emptyBlock3(parser bchain.BlockChainParser) *bchain.Block {
	return &bchain.Block{
		BlockHeader: bchain.BlockHeader{Height: 225495, Hash: "00000000000000000000000000000000000000000000000000000000000c0b03"},
		Txs: []bchain.Tx{{
			Txid: "00000000000000000000000000000000000000000000000000000000000c0b31",
			Vout: []bchain.Vout{{N: 0, ValueSat: *big.NewInt(1), ScriptPubKey: bchain.ScriptPubKey{Hex: dbtestdata.AddressToPubKeyHex(dbtestdata.Addr1, parser)}}},
		}},
	}
}

// TestImmatureCoinbase_Packed runs the upstream index test with every balance record in packed form:
// the index reads txAddresses, so the form of the balance records must not matter.
func TestImmatureCoinbase_Packed(t *testing.T) {
	forcePackedBalances(t)
	TestRocksDB_ImmatureCoinbase_BitcoinType(t)
	if packedBalanceLoads.Load() == 0 {
		t.Fatal("packed path was not used")
	}
}

// TestImmatureCoinbase_BulkConnect checks the index after a bulk connect, which writes in batches and
// leaves the index to be rebuilt, with and without the live-heap flush and packed balances.
func TestImmatureCoinbase_BulkConnect(t *testing.T) {
	for _, tt := range []struct {
		name              string
		packed, heapFlush bool
	}{{"plain", false, false}, {"packed", true, false}, {"heap flush", false, true}, {"packed heap flush", true, true}} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.packed {
				forcePackedBalances(t)
			}
			d := setupRocksDB(t, immatureTestParser())
			defer closeAndDestroyRocksDB(t, d)
			if tt.heapFlush {
				d.bulkMaxHeapBytes = bulkHeapMinLimit
			}
			bc, err := d.InitBulkConnect()
			if err != nil {
				t.Fatal(err)
			}
			for _, block := range []*bchain.Block{dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser)} {
				if tt.heapFlush {
					reads := 0
					bc.heapGuard.read = func() uint64 {
						reads++
						if reads%2 == 1 {
							return 1 << 40
						}
						return 0
					}
					bc.heapGuard.blocks = bulkHeapCheckEvery - 1
				}
				if err := bc.ConnectBlock(block, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := bc.Close(); err != nil {
				t.Fatal(err)
			}
			checkImmature(t, d, "after bulk connect", dbtestdata.SatB2T4AA)
			if err := d.ConnectBlock(emptyBlock3(d.chainParser)); err != nil {
				t.Fatal(err)
			}
			checkImmature(t, d, "matured", dbtestdata.SatZero)
		})
	}
}

// TestCoinbaseIndexedWithoutInput covers a Zcash V7 coinbase indexed before it was given a coinbase
// input: only the input marker is missing. Balances, address history and a reorg are unaffected.
func TestCoinbaseIndexedWithoutInput(t *testing.T) {
	addrs := []string{dbtestdata.Addr1, dbtestdata.Addr5, dbtestdata.Addr8, dbtestdata.AddrA}
	type state struct {
		balances []*AddrBalance
		history  []string
	}
	index := func(emptyVin bool) (coinbase *TxAddresses, connected, disconnected state) {
		d := setupRocksDB(t, immatureTestParser())
		defer closeAndDestroyRocksDB(t, d)
		read := func() (s state) {
			for _, a := range addrs {
				desc := addressToAddrDesc(a, d.chainParser)
				ab, err := d.GetAddrDescBalance(desc, AddressBalanceDetailUTXO)
				if err != nil {
					t.Fatal(err)
				}
				s.balances = append(s.balances, ab)
				if err := d.GetAddrDescTransactions(desc, 0, 1000000, func(txid string, height uint32, indexes []int32) error {
					s.history = append(s.history, a+" "+txid)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			return s
		}
		block2 := dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser)
		txid := ""
		for i := range block2.Txs {
			if vin := block2.Txs[i].Vin; len(vin) == 1 && vin[0].Coinbase != "" {
				txid = block2.Txs[i].Txid
				if emptyVin {
					block2.Txs[i].Vin = nil
				}
			}
		}
		for _, b := range []*bchain.Block{dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser), block2} {
			if err := d.ConnectBlock(b); err != nil {
				t.Fatal(err)
			}
		}
		coinbase, err := d.GetTxAddresses(txid)
		if err != nil || coinbase == nil {
			t.Fatal("coinbase not indexed", err)
		}
		if emptyVin {
			d.invalidateImmatureCoinbase()
			checkImmature(t, d, "coinbase without input", dbtestdata.SatZero)
		} else {
			checkImmature(t, d, "coinbase", dbtestdata.SatB2T4AA)
		}
		connected = read()
		if err := d.DisconnectBlockRangeBitcoinType(225494, 225494); err != nil {
			t.Fatal(err)
		}
		return coinbase, connected, read()
	}
	good, goodConnected, goodDisconnected := index(false)
	old, oldConnected, oldDisconnected := index(true)
	if len(good.Inputs) != 1 || len(old.Inputs) != 0 {
		t.Fatalf("inputs: %d with the fix, %d without, want 1 and 0", len(good.Inputs), len(old.Inputs))
	}
	if !reflect.DeepEqual(good.Outputs, old.Outputs) {
		t.Errorf("outputs differ: %+v, %+v", good.Outputs, old.Outputs)
	}
	if !reflect.DeepEqual(goodConnected, oldConnected) {
		t.Errorf("connected state differs:\n%+v\n%+v", goodConnected, oldConnected)
	}
	if !reflect.DeepEqual(goodDisconnected, oldDisconnected) {
		t.Errorf("disconnected state differs:\n%+v\n%+v", goodDisconnected, oldDisconnected)
	}
}

// TestMigrateToV8_BitcoinType opens a v7 UTXO database, which changes only the version of the columns.
func TestMigrateToV8_BitcoinType(t *testing.T) {
	for _, packed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "packed"}[packed], func(t *testing.T) {
			if packed {
				forcePackedBalances(t)
			}
			d := setupRocksDB(t, immatureTestParser())
			path := d.path
			defer os.RemoveAll(path)
			if err := d.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock1(d.chainParser)); err != nil {
				t.Fatal(err)
			}
			desc := addressToAddrDesc(dbtestdata.Addr2, d.chainParser)
			before, err := d.GetAddrDescBalance(desc, AddressBalanceDetailUTXO)
			if err != nil || before == nil {
				t.Fatal("no balance", err)
			}
			for i := range d.is.DbColumns {
				d.is.DbColumns[i].Version = 7
			}
			if err := d.StoreInternalState(d.is); err != nil {
				t.Fatal(err)
			}
			if err := d.Close(); err != nil {
				t.Fatal(err)
			}
			d, err = NewRocksDB(path, 100000, -1, immatureTestParser(), nil, false)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			is, err := d.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
			if err != nil {
				t.Fatal(err)
			}
			d.SetInternalState(is)
			for _, col := range is.DbColumns {
				if col.Version != 8 {
					t.Fatalf("column %s has version %d, want 8", col.Name, col.Version)
				}
			}
			after, err := d.GetAddrDescBalance(desc, AddressBalanceDetailUTXO)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("balance changed: %+v, %+v", before, after)
			}
			if err := d.ConnectBlock(dbtestdata.GetTestBitcoinTypeBlock2(d.chainParser)); err != nil {
				t.Fatal(err)
			}
			checkImmature(t, d, "block after the migration", dbtestdata.SatB2T4AA)
		})
	}
}
