package purchase

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/dbpool"
	"pdbgen/internal/example/purchase/ptable"
	"pdbgen/internal/pgproxy"
	"pdbgen/readxml"
)

// open 建好示例的表，经过代理打开连接池；测试结束时删掉整个 schema。返回的 conn 直连数据库，用来看库里的结果。
func open(t *testing.T) (*pgproxy.Proxy, *pgx.Conn) {
	t.Helper()
	schema, err := readxml.LoadSchema("pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(t.Context(), schema.URL)
	if err != nil {
		if os.Getenv("PDBGEN_REQUIRE_DB") != "" {
			t.Fatal(err)
		}
		t.Skipf("跳过集成测试，连不上 pdb.xml 里的数据库: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	ddl, err := exec.Command("go", "run", "../../../gen/ddl", "-schema", "pdb.xml", "-base", "empty").Output()
	if err != nil {
		t.Fatal(err)
	}
	drop := "DROP SCHEMA IF EXISTS " + schema.Schema + " CASCADE;\n"
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), drop); err != nil {
			t.Error(err)
		}
	})
	if _, err := conn.Exec(t.Context(), drop+string(ddl)); err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(schema.URL)
	if err != nil {
		t.Fatal(err)
	}
	link := pgproxy.Start(t, u.Host, 0)
	u.Host = link.Addr
	cfg := dbpool.SchemaConfig(schema)
	cfg.URL = u.String()
	if err := dbpool.Open(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dbpool.Close)
	return link, conn
}

func newWallet(t *testing.T, uid, coins int64) {
	t.Helper()
	if err := dbpool.WithTx(t.Context(), func(ctx context.Context) error {
		w := ptable.NewWallet()
		w.SetUid(uid)
		w.SetCoins(coins)
		ptable.WalletTable.Insert(ctx, w)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// check 核对玩家的资产：余额不是负的，扣掉的币等于订单总价，道具和订单一致。initial 是初始余额，orders 是应该有几单。
func check(t *testing.T, conn *pgx.Conn, uid, initial int64, orders int) {
	t.Helper()
	var coins, cost, wrongItems int64
	var n int
	if err := conn.QueryRow(t.Context(), `
		WITH o AS (SELECT * FROM pdbgen_purchase_example.purchase_order WHERE uid = $1),
		     i AS (SELECT item_id, count FROM pdbgen_purchase_example.item WHERE uid = $1)
		SELECT (SELECT coins FROM pdbgen_purchase_example.wallet WHERE uid = $1),
		       (SELECT COALESCE(sum(cost), 0)::bigint FROM o),
		       (SELECT count(*) FROM o),
		       (SELECT count(*) FROM i FULL JOIN (SELECT item_id, sum(count) AS count FROM o GROUP BY item_id) s USING (item_id)
		         WHERE i.count IS DISTINCT FROM s.count)`, uid).Scan(&coins, &cost, &n, &wrongItems); err != nil {
		t.Fatal(err)
	}
	if coins < 0 || initial-coins != cost || wrongItems != 0 || n != orders {
		t.Errorf("uid=%d 资产不对: 初始 %d，剩 %d，订单总价 %d；%d 单（期望 %d）；%d 种道具和订单对不上", uid, initial, coins, cost, n, orders, wrongItems)
	}
}

func TestPurchase(t *testing.T) {
	link, conn := open(t)
	ctx := t.Context()
	const uid = 1
	newWallet(t, uid, 100)

	first, err := Purchase(ctx, uid, 1, 1, 3)
	if err != nil || first.Cost != 30 || first.CoinsAfter != 70 || first.Replayed {
		t.Fatalf("第一次: %+v %v", first, err)
	}
	if _, err := Purchase(ctx, uid, 2, 2, 1); err != nil { // 余额又变了
		t.Fatal(err)
	}
	again, err := Purchase(ctx, uid, 1, 1, 3)
	if err != nil || !again.Replayed || again.OrderID != first.OrderID || again.Cost != 30 || again.CoinsAfter != 70 {
		t.Fatalf("重复请求应该返回当时的结果: %+v %v", again, err)
	}
	check(t, conn, uid, 100, 2)

	for _, tc := range []struct {
		name           string
		uid, requestID int64
		item, count    int32
		want           error
	}{
		{"同一个 ID 买别的", uid, 1, 2, 3, ErrRequestMismatch},
		{"同一个 ID 改数量", uid, 1, 1, 4, ErrRequestMismatch},
		{"钱不够", uid, 3, 2, 2, ErrNotEnoughCoins},
		{"没有钱包", 404, 3, 1, 1, ErrNotEnoughCoins},
		{"数量是 0", uid, 3, 1, 0, ErrInvalid},
		{"数量是负的", uid, 3, 1, -1, ErrInvalid},
		{"数量太大", uid, 3, 1, maxCount + 1, ErrInvalid},
		{"没有这个道具", uid, 3, 9, 1, ErrInvalid},
	} {
		if r, err := Purchase(ctx, tc.uid, tc.requestID, tc.item, tc.count); r != nil || !errors.Is(err, tc.want) {
			t.Errorf("%s: 期望 %v，实际 %+v %v", tc.name, tc.want, r, err)
		}
	}
	check(t, conn, uid, 100, 2)

	if _, err := Purchase(ctx, uid, 3, 1, 1); err != nil { // 失败的请求没有记下来，条件满足了可以用同一个 ID 再买
		t.Fatal(err)
	}
	check(t, conn, uid, 100, 3)

	// 提交成功，结果丢在路上：重试拿到原来的结果，不再扣钱
	link.LoseCommits.Store(1)
	if r, err := Purchase(ctx, uid, 4, 1, 1); r != nil || !errors.Is(err, dbpool.ErrCommitUnknown) {
		t.Fatalf("应该是 ErrCommitUnknown: %+v %v", r, err)
	}
	r, err := Purchase(ctx, uid, 4, 1, 1)
	if err != nil || !r.Replayed || r.CoinsAfter != 100-30-35-10-10 {
		t.Fatalf("重试应该返回已经成功的那一单: %+v %v", r, err)
	}
	check(t, conn, uid, 100, 4)
}

// TestPurchaseItemCount 道具的累计数量：加到上限为止都能买，再多、或者库里已经是负数时报错，什么都不改。
func TestPurchaseItemCount(t *testing.T) {
	_, conn := open(t)
	const coins, count = 100, 3
	for i, tc := range []struct {
		have int64
		ok   bool
	}{
		{0, true}, {7, true}, {math.MaxInt64 - count, true},
		{math.MaxInt64 - count + 1, false}, {math.MaxInt64, false}, {-1, false}, {math.MinInt64, false},
	} {
		uid := int64(100 + i)
		newWallet(t, uid, coins)
		if _, err := conn.Exec(t.Context(), `INSERT INTO pdbgen_purchase_example.item (uid, item_id, count) VALUES ($1, 1, $2)`, uid, tc.have); err != nil {
			t.Fatal(err)
		}
		r, err := Purchase(t.Context(), uid, 1, 1, count)
		wantCoins, wantHave, wantOrders := int64(coins), tc.have, 0
		if tc.ok {
			wantCoins, wantHave, wantOrders = coins-30, tc.have+count, 1
			if err != nil {
				t.Fatalf("已有 %d: %v", tc.have, err)
			}
			if again, err := Purchase(t.Context(), uid, 1, 1, count); err != nil || !again.Replayed || again.OrderID != r.OrderID { // 到了上限也能重放
				t.Errorf("已有 %d，重复请求: %+v %v", tc.have, again, err)
			}
		} else if r != nil || !errors.Is(err, ErrItemCount) {
			t.Errorf("已有 %d: 期望 ErrItemCount，实际 %+v %v", tc.have, r, err)
		}
		var gotCoins, gotHave int64
		var gotOrders int
		if err := conn.QueryRow(t.Context(), `SELECT (SELECT coins FROM pdbgen_purchase_example.wallet WHERE uid = $1),
			(SELECT count FROM pdbgen_purchase_example.item WHERE uid = $1), (SELECT count(*) FROM pdbgen_purchase_example.purchase_order WHERE uid = $1)`,
			uid).Scan(&gotCoins, &gotHave, &gotOrders); err != nil {
			t.Fatal(err)
		}
		if gotCoins != wantCoins || gotHave != wantHave || gotOrders != wantOrders {
			t.Errorf("已有 %d: 期望余额 %d、道具 %d、%d 单，实际 %d、%d、%d", tc.have, wantCoins, wantHave, wantOrders, gotCoins, gotHave, gotOrders)
		}
	}
}

// TestPurchaseUniqueConflict 没拿玩家锁的代码抢先写了同一个请求的订单：唯一索引只让一个成功，另一个整个回滚，返回那一单的结果。
func TestPurchaseUniqueConflict(t *testing.T) {
	_, conn := open(t)
	const uid = 2
	newWallet(t, uid, 100)
	for i, count := range []int32{2, 5} { // 第二轮抢先的那一单买的数量不一样
		requestID := int64(i + 1)
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO pdbgen_purchase_example.purchase_order
			(uid, request_id, item_id, count, cost, coins_after, created_at) VALUES ($1, $2, 1, $3, 0, 100, 0)`, uid, requestID, count); err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			r   *PurchaseResult
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			r, err := Purchase(t.Context(), uid, requestID, 1, 2)
			done <- outcome{r, err}
		}()
		// 等到它插订单时被唯一索引挡住，再提交
		for waiting := false; !waiting; time.Sleep(time.Millisecond) {
			select {
			case got := <-done:
				t.Fatalf("没有等唯一索引就结束了: %+v %v", got.r, got.err)
			default:
			}
			if err := tx.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype = 'transactionid' AND NOT granted AND transactionid = pg_current_xact_id()::xid)`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := <-done
		if i == 0 && (got.err != nil || !got.r.Replayed || got.r.CoinsAfter != 100) {
			t.Errorf("应该返回抢先的那一单: %+v %v", got.r, got.err)
		}
		if i == 1 && !errors.Is(got.err, ErrRequestMismatch) {
			t.Errorf("参数不同应该是 ErrRequestMismatch: %+v %v", got.r, got.err)
		}
	}
	var coins, items int64
	if err := conn.QueryRow(t.Context(), `SELECT coins, (SELECT count(*) FROM pdbgen_purchase_example.item WHERE uid = $1)
		FROM pdbgen_purchase_example.wallet WHERE uid = $1`, uid).Scan(&coins, &items); err != nil || coins != 100 || items != 0 {
		t.Errorf("没成功的购买应该什么都没改: coins=%d items=%d err=%v", coins, items, err)
	}
}

// TestPurchaseUnderFaults 很多请求同时来，同一个请求重复发，提交的结果随机丢失、调用方随机取消。
// 每个请求一直重试到有确定的结果。验证的是幂等，不只是资产守恒（整个请求多做一遍，资产也是平的）：
//   - 一个请求最多真正买成一次，每次调用返回的订单、总价、余额都一样；
//   - 库里的订单和说成功的请求一个不多、一个不少，内容也一样，所以说失败的都没有订单；
//   - 扣掉的币、增加的道具等于这些订单的合计（check）。
func TestPurchaseUnderFaults(t *testing.T) {
	link, conn := open(t)
	const players, requests, senders, coins = 4, 40, 3, 1500
	for uid := range int64(players) {
		newWallet(t, uid+10, coins)
	}
	seed := rand.Uint64()
	t.Logf("种子 %d", seed)

	type key struct{ uid, requestID int64 }
	var mu sync.Mutex
	orders := map[key]PurchaseResult{} // 说成功的请求和它的结果，Replayed 都清成 false
	bought := map[key]int{}            // 真正买成（不是重放）的次数
	poor := map[key]bool{}             // 说过钱不够的请求
	counts := map[string]int{}
	params := func(requestID int64) (item, count int32) { return int32(requestID%2 + 1), int32(requestID%5 + 1) }
	count := func(what string) { mu.Lock(); counts[what]++; mu.Unlock() }

	var wg sync.WaitGroup
	for sender := range uint64(senders) { // 每个请求由几个 goroutine 各发一遍
		for uid := range int64(players) {
			wg.Go(func() {
				r := rand.New(rand.NewPCG(seed, sender<<32|uint64(uid)))
				for _, i := range r.Perm(requests) {
					k := key{uid + 10, int64(i)}
					item, n := params(k.requestID) // 同一个请求的参数总是一样
					for {
						ctx, cancel := context.WithCancel(t.Context())
						switch r.IntN(10) {
						case 0:
							link.LoseCommits.Add(1)
						case 1:
							time.AfterFunc(time.Duration(r.IntN(3000))*time.Microsecond, cancel)
						}
						result, err := Purchase(ctx, k.uid, k.requestID, item, n)
						cancel()
						if err == nil {
							count(fmt.Sprintf("成功 replayed=%v", result.Replayed))
							mu.Lock()
							if !result.Replayed {
								bought[k]++
							}
							result.Replayed = false
							if first, ok := orders[k]; ok && first != *result {
								t.Errorf("请求 %v 前后两次的结果不一样: %+v 和 %+v", k, first, *result)
							}
							orders[k] = *result
							mu.Unlock()
							break
						}
						if errors.Is(err, ErrNotEnoughCoins) {
							count("钱不够")
							mu.Lock()
							poor[k] = true
							mu.Unlock()
							break
						}
						switch {
						case errors.Is(err, dbpool.ErrCommitUnknown):
							count("结果未知")
						case errors.Is(err, dbpool.ErrAdvisoryLockNotAcquired):
							count("忙")
							time.Sleep(time.Duration(r.IntN(3)) * time.Millisecond)
						case errors.Is(err, context.Canceled):
							count("取消")
						default:
							t.Errorf("意外的错误: %v", err)
							return
						}
					}
				}
			})
		}
	}
	wg.Wait()
	t.Logf("%v", counts)
	if counts["结果未知"] == 0 || counts["成功 replayed=true"] == 0 || counts["钱不够"] == 0 {
		t.Errorf("该遇到的情况没有都遇到: %v", counts)
	}

	sold := map[int64]int{} // 每个玩家应该有几单：按说成功的请求算，不能从库里数，那样多几单也看不出来
	for k := range orders {
		sold[k.uid]++
	}
	inDB := map[key]PurchaseResult{}
	rows, err := conn.Query(t.Context(), `SELECT uid, request_id, item_id, count, id, cost, coins_after FROM pdbgen_purchase_example.purchase_order`)
	if err != nil {
		t.Fatal(err)
	}
	var k key
	var item, n int32
	var r PurchaseResult
	if _, err := pgx.ForEachRow(rows, []any{&k.uid, &k.requestID, &item, &n, &r.OrderID, &r.Cost, &r.CoinsAfter}, func() error {
		if wantItem, wantN := params(k.requestID); item != wantItem || n != wantN {
			t.Errorf("请求 %v 要买 %d 个 %d，订单是 %d 个 %d", k, wantN, wantItem, n, item)
		}
		if first, ok := inDB[k]; ok { // 正常情况下唯一索引会拦住，这里不靠它
			t.Errorf("请求 %v 在库里不止一单: 订单 %d 和 %d", k, first.OrderID, r.OrderID)
		}
		inDB[k] = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(orders, inDB) {
		t.Errorf("说成功的请求和库里的订单不一样:\n%v\n%v", orders, inDB)
	}
	for uid := range int64(players) {
		check(t, conn, uid+10, coins, sold[uid+10])
		for i := range int64(requests) {
			k := key{uid + 10, i}
			_, ok := orders[k]
			// 这里没有充值，余额只会变少：钱不够的请求之后也买不成，所以每个请求只能有一种结局。
			// 有充值时，先钱不够、后来成功是正常的（见 TestPurchase）
			if ok == poor[k] {
				t.Errorf("请求 %v 应该要么成功、要么钱不够: 成功 %v，钱不够 %v", k, ok, poor[k])
			}
			if bought[k] > 1 {
				t.Errorf("请求 %v 真的买了 %d 次", k, bought[k])
			}
		}
	}
}
