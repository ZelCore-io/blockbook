//go:build unittest

package db

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math/big"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"testing"
	"time"
)

// The huge record test is skipped unless BB_HOTADDR_PERF=1. The unpacked path needs several GB at 20M entries,
// it runs only with BB_HOTADDR_PERF_OLD set. A value above 1 is the number of entries to use for that path.

const (
	perfTxidLen      = 32
	perfHugeEntries  = 20000000
	perfEntriesPerTx = 3
	perfMaxWall      = 10 * time.Second
	perfMaxHeapRatio = 3.5
)

func perfTxid(t int) []byte {
	b := make([]byte, perfTxidLen)
	binary.LittleEndian.PutUint64(b, uint64(t))
	binary.LittleEndian.PutUint64(b[8:], uint64(t)*0x9E3779B97F4A7C15)
	b[31] = 0xCC
	return b
}

func perfHeight(i int) uint32 { return uint32(100000 + i/64) }

func perfValue(i int) int64 { return int64(1000 + (i*7919)%1000000) }

func perfAppendEntry(buf []byte, txid []byte, vout int32, height uint32, value int64) []byte {
	var vb [maxPackedBigintBytes]byte
	buf = append(buf, txid...)
	buf = append(buf, vb[:packVaruint(uint(vout), vb[:])]...)
	buf = append(buf, vb[:packVaruint(uint(height), vb[:])]...)
	return append(buf, vb[:packBigint(big.NewInt(value), vb[:])]...)
}

// perfEntry returns the i-th entry of the synthetic record: one txid per 3 entries, heights ascending
func perfEntry(buf []byte, i int) []byte {
	return perfAppendEntry(buf, perfTxid(i/perfEntriesPerTx), int32(i%perfEntriesPerTx), perfHeight(i), perfValue(i))
}

func perfHeader(n int) []byte {
	var vb [maxPackedBigintBytes]byte
	var buf []byte
	buf = append(buf, vb[:packVaruint(uint(n/perfEntriesPerTx), vb[:])]...)
	buf = append(buf, vb[:packBigint(big.NewInt(123456789012), vb[:])]...)
	buf = append(buf, vb[:packBigint(big.NewInt(98765432109876), vb[:])]...)
	return buf
}

func perfRecord(n int) []byte {
	rec := make([]byte, 0, n*(perfTxidLen+9)+64)
	rec = append(rec, perfHeader(n)...)
	for i := 0; i < n; i++ {
		rec = perfEntry(rec, i)
	}
	return rec
}

// perfExpected streams the record that the operations must produce into h: the header, prefix entries, the stored
// entries except the removed ones, entries inserted after given stored entries and finally the suffix entries
func perfExpected(h hash.Hash, n int, removed map[int]bool, after map[int][][]byte, prefix, suffix [][]byte) {
	h.Write(perfHeader(n))
	for _, e := range prefix {
		h.Write(e)
	}
	var scratch []byte
	for i := 0; i < n; i++ {
		if !removed[i] {
			scratch = perfEntry(scratch[:0], i)
			h.Write(scratch)
		}
		for _, e := range after[i] {
			h.Write(e)
		}
	}
	for _, e := range suffix {
		h.Write(e)
	}
}

// perfMeter samples the heap in the background, the peak is only an estimate, between samples it can be higher
type perfMeter struct {
	mu                 sync.Mutex
	peakInuse, peakSys uint64
	baseInuse          uint64
	stopCh, done       chan struct{}
	start              time.Time
	name               string
	t                  testing.TB
}

func newPerfMeter(t testing.TB, name string) *perfMeter {
	runtime.GC()
	debug.FreeOSMemory()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m := &perfMeter{t: t, name: name, stopCh: make(chan struct{}), done: make(chan struct{}), baseInuse: ms.HeapInuse}
	m.peakInuse, m.peakSys = ms.HeapInuse, ms.Sys
	m.start = time.Now()
	go func() {
		defer close(m.done)
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-tk.C:
				m.sample()
			}
		}
	}()
	return m
}

func (m *perfMeter) sample() (inuse, sys uint64) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ms.HeapInuse > m.peakInuse {
		m.peakInuse = ms.HeapInuse
	}
	if ms.Sys > m.peakSys {
		m.peakSys = ms.Sys
	}
	return ms.HeapInuse, ms.Sys
}

// phase runs f, samples the memory after it and logs the time it took
func (m *perfMeter) phase(name string, f func()) {
	t0 := time.Now()
	f()
	d := time.Since(t0)
	inuse, sys := m.sample()
	m.t.Logf("  %-8s %-26s %10v heapInuse %7.1f MiB sys %7.1f MiB", m.name, name, d.Round(time.Millisecond), mib(inuse), mib(sys))
}

func (m *perfMeter) stop() (wall time.Duration, peakInuse, peakSys uint64) {
	wall = time.Since(m.start)
	m.sample()
	close(m.stopCh)
	<-m.done
	m.mu.Lock()
	defer m.mu.Unlock()
	return wall, m.peakInuse, m.peakSys
}

func mib[T ~uint64 | ~int | ~float64](v T) float64 { return float64(v) / (1 << 20) }

// perfConnectOps does what connecting a block does to a hot address: adds and spends. It returns the entries that
// are expected to be removed and added.
func perfConnectOps(ab *AddrBalance, n int, adds, spends, notFound int) (removed map[int]bool, suffix [][]byte) {
	removed = make(map[int]bool)
	for k := 0; k < adds; k++ {
		u := &Utxo{BtxID: perfTxid(n/perfEntriesPerTx + 1 + k), Vout: 0, Height: perfHeight(n) + 1, ValueSat: *big.NewInt(int64(5000 + k))}
		ab.addUtxo(u)
		suffix = append(suffix, perfAppendEntry(nil, u.BtxID, u.Vout, u.Height, int64(5000+k)))
	}
	for k := 0; k < spends; k++ {
		i := (n/spends)*k + 1
		if !ab.markUtxoAsSpent(perfTxid(i/perfEntriesPerTx), int32(i%perfEntriesPerTx)) {
			panic(fmt.Sprintf("entry %d not found", i))
		}
		removed[i] = true
	}
	for k := 0; k < notFound; k++ {
		if ab.markUtxoAsSpent(perfTxid(n/perfEntriesPerTx+100+k), 0) {
			panic("a utxo that does not exist was found")
		}
	}
	return removed, suffix
}

// perfDisconnectOps does what disconnecting a block does: 3 utxos are inserted after the entries of their tx,
// 2 of a tx that is not in the list are appended with an older height, which makes the list unsorted, 4 existing
// utxos and 1 missing are spent.
func perfDisconnectOps(ab *AddrBalance, n int) (removed map[int]bool, after map[int][][]byte, prefix [][]byte) {
	removed = make(map[int]bool)
	after = make(map[int][][]byte)
	for k := 0; k < 3; k++ {
		tx := (n / perfEntriesPerTx) * (k + 1) / 4
		last := tx*perfEntriesPerTx + perfEntriesPerTx - 1
		u := &Utxo{BtxID: perfTxid(tx), Vout: 5, Height: perfHeight(last), ValueSat: *big.NewInt(int64(7000 + k))}
		ab.addUtxoInDisconnect(u)
		after[last] = append(after[last], perfAppendEntry(nil, u.BtxID, u.Vout, u.Height, int64(7000+k)))
	}
	for k := 0; k < 2; k++ {
		u := &Utxo{BtxID: perfTxid(n/perfEntriesPerTx + 1000 + k), Vout: 0, Height: uint32(50 + k), ValueSat: *big.NewInt(int64(9000 + k))}
		ab.addUtxoInDisconnect(u)
		prefix = append(prefix, perfAppendEntry(nil, u.BtxID, u.Vout, u.Height, int64(9000+k)))
	}
	for k := 0; k < 4; k++ {
		i := (n/5)*k + 2
		if !ab.markUtxoAsSpent(perfTxid(i/perfEntriesPerTx), int32(i%perfEntriesPerTx)) {
			panic(fmt.Sprintf("entry %d not found", i))
		}
		removed[i] = true
	}
	if ab.markUtxoAsSpent(perfTxid(n/perfEntriesPerTx+100), 0) {
		panic("a utxo that does not exist was found")
	}
	return removed, after, prefix
}

type perfResult struct {
	wall       time.Duration
	peakInuse  uint64
	peakSys    uint64
	baseInuse  uint64
	recordSize int
	outCap     int
	outLen     int
	outSum     [sha256.Size]byte
}

func perfLoad(rec []byte, packed bool) *AddrBalance {
	if packed {
		ab := unpackAddrBalancePacked(rec, perfTxidLen)
		if ab == nil {
			panic("record is not canonical")
		}
		return ab
	}
	ab, err := unpackAddrBalance(rec, perfTxidLen, addressBalanceDetailUTXOIndexed)
	if err != nil {
		panic(err)
	}
	return ab
}

// perfRun measures a scenario: load, operations, (disconnect only: compaction) and packing of the record
func perfRun(t *testing.T, rec []byte, n int, packed, disconnect bool) perfResult {
	path := "unpacked"
	if packed {
		path = "packed"
	}
	scenario := "connect"
	if disconnect {
		scenario = "disconnect"
	}
	t.Logf("%s %s, %d entries, record %.1f MiB", path, scenario, n, mib(len(rec)))
	m := newPerfMeter(t, path)
	var ab *AddrBalance
	m.phase("load", func() { ab = perfLoad(rec, packed) })
	h := sha256.New()
	var out []byte
	// the expected record is hashed after the measurement
	var expect func()
	m.phase("operations", func() {
		if disconnect {
			removed, after, prefix := perfDisconnectOps(ab, n)
			expect = func() { perfExpected(h, n, removed, after, prefix, nil) }
		} else {
			removed, suffix := perfConnectOps(ab, n, 10, 8, 2)
			expect = func() { perfExpected(h, n, removed, nil, nil, suffix) }
		}
	})
	if disconnect {
		m.phase("compactForDisconnect", ab.compactForDisconnect)
	}
	varBuf := make([]byte, maxPackedBigintBytes)
	m.phase("packAddrBalance", func() { out = packAddrBalance(ab, nil, varBuf) })
	wall, peakInuse, peakSys := m.stop()
	r := perfResult{wall: wall, peakInuse: peakInuse, peakSys: peakSys, baseInuse: m.baseInuse, recordSize: len(rec), outCap: cap(out), outLen: len(out)}
	expect()
	r.outSum = sha256.Sum256(out)
	var want [sha256.Size]byte
	copy(want[:], h.Sum(nil))
	if r.outSum != want {
		t.Errorf("%s %s: the stored record differs from the expected one", path, scenario)
	}
	t.Logf("RESULT %-8s %-10s entries %d record %.1f MiB: wall %v, peak heapInuse %.1f MiB (%.2fx record, %.2fx over the %.1f MiB before), peak sys %.1f MiB, out %.1f MiB cap %.1f MiB",
		path, scenario, n, mib(len(rec)), wall.Round(time.Millisecond), mib(peakInuse), float64(peakInuse)/float64(len(rec)),
		float64(peakInuse-m.baseInuse)/float64(len(rec)), mib(m.baseInuse), mib(peakSys), mib(len(out)), mib(cap(out)))
	return r
}

func Test_packedBalance_hugeRecord(t *testing.T) {
	if os.Getenv("BB_HOTADDR_PERF") == "" {
		t.Skip("set BB_HOTADDR_PERF=1 to run")
	}
	oldEntries := 0
	if v := os.Getenv("BB_HOTADDR_PERF_OLD"); v != "" {
		oldEntries = perfHugeEntries
		if x, err := strconv.Atoi(v); err == nil && x > 1 {
			oldEntries = x
		}
	}
	n := perfHugeEntries
	t0 := time.Now()
	rec := perfRecord(n)
	t.Logf("synthetic record: %d entries, %.1f MiB, built in %v", n, mib(len(rec)), time.Since(t0).Round(time.Millisecond))
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	t.Logf("heap with the record only: alloc %.1f MiB, inuse %.1f MiB", mib(ms.HeapAlloc), mib(ms.HeapInuse))

	for _, disconnect := range []bool{false, true} {
		name := "connect"
		if disconnect {
			name = "disconnect"
		}
		t.Run("packed/"+name, func(t *testing.T) {
			r := perfRun(t, rec, n, true, disconnect)
			// the heap before the run holds the record itself; in the node it is read from RocksDB into memory
			// that is not part of the Go heap, so what the packed path adds on top of that is what counts
			if limit := perfMaxHeapRatio * float64(len(rec)); float64(r.peakInuse-r.baseInuse) >= limit {
				t.Errorf("peak heap grew by %.1f MiB, limit %.1f MiB", mib(r.peakInuse-r.baseInuse), mib(limit))
			}
			if r.wall >= perfMaxWall {
				t.Errorf("wall time %v, limit %v", r.wall, perfMaxWall)
			}
			// the record is built once with the size of the input, a second full reallocation would show here
			if r.outCap > r.recordSize+(64<<10) {
				t.Errorf("output buffer capacity %d is more than the record size %d plus slack, it was reallocated", r.outCap, r.recordSize)
			}
		})
	}

	t.Run("packed/spendCost", func(t *testing.T) {
		ab := perfLoad(rec, true)
		const spends = 50
		var total, worst time.Duration
		for k := 0; k < spends; k++ {
			i := (n/spends)*k + 1
			t0 := time.Now()
			ok := ab.markUtxoAsSpent(perfTxid(i/perfEntriesPerTx), int32(i%perfEntriesPerTx))
			d := time.Since(t0)
			if !ok {
				t.Fatalf("entry %d not found", i)
			}
			total += d
			if d > worst {
				worst = d
			}
		}
		t0 := time.Now()
		if ab.markUtxoAsSpent(perfTxid(n/perfEntriesPerTx+100), 0) {
			t.Fatal("a missing utxo was found")
		}
		missing := time.Since(t0)
		t.Logf("RESULT spendCost: %d spends spread over %d entries: total %v, mean %v, worst %v; one not found: %v",
			spends, n, total.Round(time.Millisecond), (total / spends).Round(time.Microsecond), worst.Round(time.Millisecond), missing.Round(time.Millisecond))
		if total >= perfMaxWall {
			t.Errorf("%d spends took %v, limit %v", spends, total, perfMaxWall)
		}
		p := ab.packed
		t.Logf("RESULT off: len %d cap %d, over-allocation %.1f MiB (%.2f%% of the record)",
			len(p.off), cap(p.off), mib(4*(cap(p.off)-len(p.off))), 100*float64(4*(cap(p.off)-len(p.off)))/float64(len(rec)))
	})

	// a consolidation: 10,000 spends spread over the list in one block, the txid index is built after
	// packedIndexAfterLookups linear lookups and answers the rest
	t.Run("packed/spend10k", func(t *testing.T) {
		const spends = 10000
		m := newPerfMeter(t, "packed")
		var ab *AddrBalance
		m.phase("load", func() { ab = perfLoad(rec, true) })
		var removed map[int]bool
		m.phase("10000 spends", func() { removed, _ = perfConnectOps(ab, n, 0, spends, 1) })
		var out []byte
		varBuf := make([]byte, maxPackedBigintBytes)
		m.phase("packAddrBalance", func() { out = packAddrBalance(ab, nil, varBuf) })
		wall, peakInuse, _ := m.stop()
		h := sha256.New()
		perfExpected(h, n, removed, nil, nil, nil)
		if got := sha256.Sum256(out); !bytes.Equal(h.Sum(nil), got[:]) {
			t.Error("the stored record differs from the expected one")
		}
		p := ab.packed
		if p.idx == nil || p.stats.indexes != 1 {
			t.Fatalf("txid index built %d times", p.stats.indexes)
		}
		t.Logf("RESULT spend10k: %d spends over %d entries: wall %v (load, spends and pack), peak heapInuse %.1f MiB over the %.1f MiB before; index %d prefixes, %.1f MiB",
			spends, n, wall.Round(time.Millisecond), mib(peakInuse-m.baseInuse), mib(m.baseInuse), len(p.idx.prefixes), mib(12*len(p.idx.prefixes)))
		if wall >= perfMaxWall {
			t.Errorf("wall time %v, limit %v", wall, perfMaxWall)
		}
	})

	if oldEntries > 0 {
		old := rec
		if oldEntries != n {
			old = perfRecord(oldEntries)
			// the packed path on the same record, for a fair comparison
			t.Run("packed/connect-same-size", func(t *testing.T) { perfRun(t, old, oldEntries, true, false) })
			t.Run("packed/disconnect-same-size", func(t *testing.T) { perfRun(t, old, oldEntries, true, true) })
		}
		t.Run("unpacked/connect", func(t *testing.T) { perfRun(t, old, oldEntries, false, false) })
		t.Run("unpacked/disconnect", func(t *testing.T) { perfRun(t, old, oldEntries, false, true) })
	}
}

// perfBenchmarkRecord is built outside of the timed loop
func perfBenchmarkRecord(size int) (rec []byte, n int) {
	// an entry of the synthetic record takes 40 bytes
	n = size / (perfTxidLen + 8)
	return perfRecord(n), n
}

func Benchmark_packedVsUnpacked(b *testing.B) {
	for _, size := range []struct {
		name  string
		bytes int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"16MiB", 16 << 20}} {
		rec, n := perfBenchmarkRecord(size.bytes)
		for _, packed := range []bool{false, true} {
			name := "unpacked"
			if packed {
				name = "packed"
			}
			b.Run(name+"/"+size.name, func(b *testing.B) {
				varBuf := make([]byte, maxPackedBigintBytes)
				var out []byte
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ab := perfLoad(rec, packed)
					perfConnectOps(ab, n, 10, 10, 0)
					out = packAddrBalance(ab, out, varBuf)
				}
				b.StopTimer()
				if len(out) == 0 || !bytes.HasPrefix(out, perfHeader(n)) {
					b.Fatal("unexpected record")
				}
			})
		}
	}
}
