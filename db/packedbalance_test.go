//go:build unittest

package db

import (
	"bytes"
	"math"
	"math/big"
	"testing"
)

const packedTestTxidLen = 32

func packedTestUtxos(n int, mod func(i int, u *Utxo)) []Utxo {
	utxos := make([]Utxo, n)
	for i := range utxos {
		txid := make([]byte, packedTestTxidLen)
		txid[0] = byte(i)
		txid[1] = byte(i >> 8)
		txid[31] = 0xAA
		utxos[i] = Utxo{BtxID: txid, Vout: int32(i % 7), Height: uint32(1000 + i), ValueSat: *big.NewInt(int64(i)*1000 + 1)}
		if mod != nil {
			mod(i, &utxos[i])
		}
	}
	return utxos
}

func splitPackedTestRecord(rec []byte) (hdr *AddrBalance, body []byte) {
	txs, l := unpackVaruint(rec)
	sentSat, sl := unpackBigint(rec[l:])
	balanceSat, bl := unpackBigint(rec[l+sl:])
	return &AddrBalance{Txs: uint32(txs), SentSat: sentSat, BalanceSat: balanceSat}, rec[l+sl+bl:]
}

func Test_newPackedUtxos_roundTrip(t *testing.T) {
	huge, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	tests := []struct {
		name  string
		utxos []Utxo
		extra []byte
	}{
		{name: "empty"},
		{name: "one", utxos: packedTestUtxos(1, nil)},
		{name: "fifteen", utxos: packedTestUtxos(15, nil)},
		{name: "sixteen", utxos: packedTestUtxos(16, nil)},
		{name: "three-hundred", utxos: packedTestUtxos(300, nil)},
		{name: "zero-value", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.Vout = 0; u.Height = 0; u.ValueSat = *big.NewInt(0) })},
		{name: "value>2^64", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.ValueSat = *huge })},
		{name: "vout=MaxInt32", utxos: packedTestUtxos(3, func(i int, u *Utxo) { u.Vout = math.MaxInt32; u.Height = math.MaxUint32 })},
		{name: "trailing-garbage", utxos: packedTestUtxos(5, nil), extra: []byte{1, 2, 3}},
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &AddrBalance{Txs: 77, SentSat: *big.NewInt(5000000), BalanceSat: *big.NewInt(1234), Utxos: tt.utxos}
			rec := append(packAddrBalance(src, nil, varBuf), tt.extra...)
			ab, err := unpackAddrBalance(rec, packedTestTxidLen, addressBalanceDetailUTXOIndexed)
			if err != nil {
				t.Fatal(err)
			}
			want := packAddrBalance(ab, nil, varBuf)
			hdr, body := splitPackedTestRecord(rec)
			p, ok := newPackedUtxos(append([]byte(nil), body...), packedTestTxidLen)
			if !ok {
				t.Fatal("newPackedUtxos rejected a canonical record")
			}
			if p.count() != len(tt.utxos) {
				t.Errorf("count() = %d, want %d", p.count(), len(tt.utxos))
			}
			if len(p.off) != len(tt.utxos)+1 {
				t.Errorf("len(off) = %d, want %d", len(p.off), len(tt.utxos)+1)
			}
			got := p.appendPacked(hdr, nil, varBuf)
			if !bytes.Equal(got, want) {
				t.Errorf("appendPacked = %x, want %x", got, want)
			}
			// via the packAddrBalance dispatch, reusing a dirty buffer
			hdr.packed = p
			got = packAddrBalance(hdr, make([]byte, 5, 1000), varBuf)
			if !bytes.Equal(got, want) {
				t.Errorf("packAddrBalance = %x, want %x", got, want)
			}
		})
	}
}

func Test_packedUtxos_emitSkipsSpentAndEmitsExtra(t *testing.T) {
	varBuf := make([]byte, maxPackedBigintBytes)
	utxos := packedTestUtxos(10, nil)
	src := &AddrBalance{Txs: 1, SentSat: *big.NewInt(1), BalanceSat: *big.NewInt(2), Utxos: utxos}
	hdr, body := splitPackedTestRecord(packAddrBalance(src, nil, varBuf))
	p, ok := newPackedUtxos(body, packedTestTxidLen)
	if !ok {
		t.Fatal("rejected")
	}
	for _, i := range []int{0, 3, 4, 9} {
		p.spent[i>>6] |= 1 << (uint(i) & 63)
	}
	add := packedTestUtxos(2, func(i int, u *Utxo) { u.BtxID[2] = 0x55 })
	spentExtra := add[1]
	spentExtra.Vout = -1
	p.extra = []Utxo{add[0], spentExtra}
	if p.count() != 12 {
		t.Errorf("count() = %d, want 12", p.count())
	}
	var live []Utxo
	for i, u := range utxos {
		if i != 0 && i != 3 && i != 4 && i != 9 {
			live = append(live, u)
		}
	}
	live = append(live, add[0])
	want := packAddrBalance(&AddrBalance{Txs: 1, SentSat: *big.NewInt(1), BalanceSat: *big.NewInt(2), Utxos: live}, nil, varBuf)
	if got := p.appendPacked(hdr, nil, varBuf); !bytes.Equal(got, want) {
		t.Errorf("appendPacked = %x, want %x", got, want)
	}
}

func Test_newPackedUtxos_rejectsNonCanonical(t *testing.T) {
	txid := make([]byte, packedTestTxidLen)
	valid := append(append([]byte(nil), txid...), 0x01, 0x02, 0x01, 0x05) // vout 1, height 2, value 5
	entry := func(vout, height, value []byte) []byte {
		b := append([]byte(nil), txid...)
		b = append(b, vout...)
		b = append(b, height...)
		return append(b, value...)
	}
	vu := func(v uint) []byte {
		b := make([]byte, 10)
		return b[:packVaruint(v, b)]
	}
	tests := []struct {
		name string
		body []byte
	}{
		{"vout-redundant-continuation", append(append([]byte(nil), valid...), entry([]byte{0x80, 0x05}, vu(1), []byte{1, 5})...)},
		{"height-redundant-continuation", entry(vu(1), []byte{0x80, 0x05}, []byte{1, 5})},
		{"bigint-leading-zero", entry(vu(1), vu(2), []byte{0x02, 0x00, 0x05})},
		{"bigint-zero-with-length", entry(vu(1), vu(2), []byte{0x01, 0x00})},
		{"bigint-too-long", entry(vu(1), vu(2), append([]byte{249}, bytes.Repeat([]byte{1}, 249)...))},
		{"vout-above-MaxInt32", entry(vu(math.MaxInt32+1), vu(2), []byte{1, 5})},
		{"height-above-MaxUint32", entry(vu(1), vu(math.MaxUint32+1), []byte{1, 5})},
		{"varuint-overflow-10-bytes", entry(bytes.Repeat([]byte{0xFF}, 10), vu(2), []byte{1, 5})},
		{"truncated-last-entry", append(append([]byte(nil), valid...), entry(vu(1), vu(2), []byte{5, 1})...)},
		{"truncated-varuint", append(append([]byte(nil), txid...), 0x80, 0x80, 0x80)},
	}
	if _, ok := newPackedUtxos(valid, packedTestTxidLen); !ok {
		t.Fatal("control entry rejected")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if p, ok := newPackedUtxos(tt.body, packedTestTxidLen); ok || p != nil {
				t.Errorf("newPackedUtxos accepted a non-canonical record")
			}
		})
	}
}
