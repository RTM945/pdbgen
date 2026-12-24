// Package purchase 是幂等写法的示例：客户端给每次购买一个请求 ID，同一个 ID 不管发几次、同时发几个，最多扣一次钱。
//
// 靠的是三件事，都是业务代码，不是框架的功能：
//   - 扣币、发道具、写订单在一个事务里，要么都有要么都没有；
//   - 先查订单再处理，同一个玩家的请求由咨询锁排队，所以后来的一定看得到前面提交的订单；
//   - 订单的唯一索引 (uid, request_id) 兜底：有代码没拿锁就写订单时，数据库只让一个成功。
//
// 调用方按结果处理：
//   - 没有错误：买到了。Replayed 表示这个请求以前就成功了，返回的是当时的结果。
//   - dbpool.ErrCommitUnknown：不知道成没成功。用同一个请求 ID 再调一次：成功过就拿到原来的结果，没有就重新买。
//   - 其他错误：什么都没有改，也没有记下这个请求。dbpool.ErrAdvisoryLockNotAcquired 是玩家忙，稍后用同一个 ID 再试。
package purchase

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbpool"
	"pdbgen/internal/example/purchase/ptable"
)

var (
	ErrInvalid         = errors.New("purchase: invalid request")
	ErrNotEnoughCoins  = errors.New("purchase: not enough coins")
	ErrItemCount       = errors.New("purchase: the item count in the bag is negative or would overflow")
	ErrRequestMismatch = errors.New("purchase: this request id was already used with a different item or count")
)

// maxCount 是一次最多买几个，也保证总价不会溢出：最贵的 35 × 999。余额先比较再减，不会变成负数。
const maxCount = 999

// prices 是单价，真实的项目里来自配置表。
var prices = map[int32]int64{1: 10, 2: 35}

type PurchaseResult struct {
	OrderID    int64
	Cost       int64
	CoinsAfter int64 // 当时扣完的余额，不是现在的
	Replayed   bool  // 以前就成功了，这次什么都没做
}

// Purchase 给玩家 uid 买 count 个 itemID，requestID 由客户端生成，重试时不变。结果怎么处理见包说明。
func Purchase(ctx context.Context, uid, requestID int64, itemID, count int32) (*PurchaseResult, error) {
	var result *PurchaseResult
	err := dbpool.Procedure(ctx, dbpool.ProcedureOptions{Lock: dbpool.TryAdvisoryLock(uid)}, func(ctx context.Context) (err error) {
		if result, err = replay(ctx, uid, requestID, itemID, count); result != nil || err != nil {
			return err
		}
		result, err = buy(ctx, uid, requestID, itemID, count)
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		// 没拿锁的代码抢先写了同一个请求的订单。这个事务已经整个回滚了，返回那一单的结果
		result = nil
		if queryErr := dbpool.Query(ctx, func(ctx context.Context) (err error) {
			result, err = replay(ctx, uid, requestID, itemID, count)
			return err
		}); queryErr != nil || result != nil {
			err = queryErr
		}
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// replay 返回这个请求以前成功的结果，没有成功过返回 nil。
func replay(ctx context.Context, uid, requestID int64, itemID, count int32) (*PurchaseResult, error) {
	o := ptable.PurchaseOrderTable.GetByUidRequestId(ctx, uid, requestID)
	if o == nil {
		return nil, nil
	}
	if o.ItemId() != itemID || o.Count() != count {
		return nil, fmt.Errorf("%w: request %d bought %d of item %d", ErrRequestMismatch, requestID, o.Count(), o.ItemId())
	}
	return &PurchaseResult{OrderID: o.Id(), Cost: o.Cost(), CoinsAfter: o.CoinsAfter(), Replayed: true}, nil
}

func buy(ctx context.Context, uid, requestID int64, itemID, count int32) (*PurchaseResult, error) {
	price, ok := prices[itemID]
	if !ok || count < 1 || count > maxCount {
		return nil, fmt.Errorf("%w: item %d, count %d", ErrInvalid, itemID, count)
	}
	cost := price * int64(count)
	wallet := ptable.WalletTable.GetByUid(ctx, uid)
	if wallet == nil || wallet.Coins() < cost {
		return nil, ErrNotEnoughCoins
	}
	wallet.SetCoins(wallet.Coins() - cost)

	item := ptable.ItemTable.GetByUidItemId(ctx, uid, itemID)
	if item == nil {
		item = ptable.NewItem()
		item.SetUid(uid)
		item.SetItemId(itemID)
		ptable.ItemTable.Insert(ctx, item)
	}
	if n := item.Count(); n < 0 || n > math.MaxInt64-int64(count) { // 返回错误，前面扣的币一起回滚
		return nil, fmt.Errorf("%w: item %d has %d, buying %d", ErrItemCount, itemID, n, count)
	}
	item.SetCount(item.Count() + int64(count))

	o := ptable.NewPurchaseOrder()
	o.SetUid(uid)
	o.SetRequestId(requestID)
	o.SetItemId(itemID)
	o.SetCount(count)
	o.SetCost(cost)
	o.SetCoinsAfter(wallet.Coins())
	o.SetCreatedAt(time.Now().Unix())
	ptable.PurchaseOrderTable.Insert(ctx, o)
	return &PurchaseResult{OrderID: o.Id(), Cost: cost, CoinsAfter: wallet.Coins()}, nil
}
