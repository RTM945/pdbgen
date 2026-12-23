package dbpool

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 从业务的角度核对资产：并发、失败、断线之后，几张表对得上账。

// TestAssetsStayConsistent 同一个玩家并发购买（扣余额、发一封邮件，两张表），中途随机失败：业务错误、panic、
// 调用方取消、连接被服务端断开。结束后扣掉的余额等于发出的邮件数，也等于成功的次数（加上结果不确定里实际提交了的）。
func TestAssetsStayConsistent(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	const balance, workers, each = 1000, 8, 40
	t.Cleanup(func() { cleanupRedEnvelope(t, context.Background(), uid); cleanupMail(t, context.Background(), uid) })
	seedRedEnvelope(t, t.Context(), uid, 1, 0, balance)

	errBusiness := errors.New("business failed")
	var bought, unknown, failed atomic.Int64
	buy := func(fault int) (err error) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return Procedure(ctx, ProcedureOptions{Lock: AdvisoryLock(uid)}, func(ctx context.Context) error {
			wallet := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1)
			wallet.SetTotal(wallet.Total() - 1)
			mail := ptable.NewMail()
			mail.SetUid(uid)
			ptable.UserMailTable.Insert(ctx, mail)
			mail.SetState(1)
			switch fault {
			case 0:
				return errBusiness
			case 1:
				panic("boom")
			case 2:
				cancel()
			case 3:
				_, _ = dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, "SELECT pg_terminate_backend(pg_backend_pid())")
			}
			return nil
		})
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range each {
				switch err := buy(rand.IntN(8)); {
				case err == nil:
					bought.Add(1)
				case errors.Is(err, ErrCommitUnknown):
					unknown.Add(1)
				default:
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()

	var left, mails, read int64
	if err := active.Load().pool.QueryRow(t.Context(), `SELECT
		(SELECT total FROM public.user_red_envelope WHERE uid = $1),
		(SELECT count(*) FROM public.user_mail WHERE uid = $1),
		(SELECT count(*) FROM public.user_mail WHERE uid = $1 AND state = 1)`, uid).Scan(&left, &mails, &read); err != nil {
		t.Fatal(err)
	}
	t.Logf("成功 %d，结果不确定 %d，失败 %d；余额 %d，邮件 %d", bought.Load(), unknown.Load(), failed.Load(), left, mails)
	if balance-left != mails || mails != read || mails < bought.Load() || mails > bought.Load()+unknown.Load() {
		t.Errorf("对不上账：扣了 %d，邮件 %d（改过状态的 %d），成功 %d，不确定 %d", balance-left, mails, read, bought.Load(), unknown.Load())
	}
	if bought.Load() == 0 || failed.Load() == 0 {
		t.Error("应该既有成功的也有失败的")
	}
}

// TestSharedPacket 很多玩家同时抢一个红包，每人点两次。红包不归哪个玩家，用双 int32 的锁串行；领取记录靠唯一索引去重。
// 已领的加剩下的等于总额，不超发、不重复领。
func TestSharedPacket(t *testing.T) {
	reopen(t, func(c *Config) { c.LockTimeout = 20 * time.Second })
	const amount, shares, players = 100, 10, 30
	base := time.Now().UnixNano()
	var packetID int64
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		p := ptable.NewGMMail()
		p.SetStartAt(amount) // 剩余金额
		p.SetEndAt(shares)   // 剩余份数
		ptable.UserGmMailTable.Insert(ctx, p)
		packetID = p.Id()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool := active.Load().pool
		_, err1 := pool.Exec(context.Background(), `DELETE FROM public.user_gm_mail WHERE id = $1`, packetID)
		_, err2 := pool.Exec(context.Background(), `DELETE FROM public.user_red_envelope WHERE uid BETWEEN $1 AND $2`, base, base+players)
		if err := errors.Join(err1, err2); err != nil {
			t.Error(err)
		}
	})

	errEmpty, errTaken := errors.New("empty"), errors.New("already taken")
	grab := func(uid int64) error {
		return Procedure(t.Context(), ProcedureOptions{Lock: AdvisoryLock2(1, int32(packetID))}, func(ctx context.Context) error {
			p := ptable.UserGmMailTable.GetById(ctx, packetID)
			if ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 7) != nil {
				return errTaken
			}
			if p.EndAt() == 0 {
				return errEmpty
			}
			got := p.StartAt() / p.EndAt()
			if p.EndAt() > 1 && got > 1 {
				got = 1 + rand.Int64N(2*got-1)
			}
			p.SetStartAt(p.StartAt() - got)
			p.SetEndAt(p.EndAt() - 1)
			claim := ptable.NewRedEnvelope()
			claim.SetUid(uid)
			claim.SetActId(7)
			claim.SetTotal(int32(got))
			ptable.UserRedEnvelopeTable.Insert(ctx, claim)
			return nil
		})
	}
	var wg sync.WaitGroup
	var won atomic.Int64
	for i := range players * 2 {
		wg.Go(func() {
			switch err := grab(base + int64(i%players)); {
			case err == nil:
				won.Add(1)
			case !errors.Is(err, errEmpty) && !errors.Is(err, errTaken):
				t.Errorf("意料之外的错误: %v", err)
			}
		})
	}
	wg.Wait()

	var left, leftShares, claimed, claims int64
	if err := active.Load().pool.QueryRow(t.Context(), `SELECT m.start_at, m.end_at, sum(e.total), count(*)
		FROM public.user_gm_mail m, public.user_red_envelope e
		WHERE m.id = $1 AND e.uid BETWEEN $2 AND $3 AND e.act_id = 7 GROUP BY m.id`, packetID, base, base+players).Scan(&left, &leftShares, &claimed, &claims); err != nil {
		t.Fatal(err)
	}
	if won.Load() != shares || claims != shares || leftShares != 0 || left != 0 || claimed != amount {
		t.Errorf("成功 %d、记录 %d、剩余份数 %d、剩余金额 %d、已领 %d", won.Load(), claims, leftShares, left, claimed)
	}
}
