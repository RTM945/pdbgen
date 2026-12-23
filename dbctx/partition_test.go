package dbctx

import (
	"cmp"
	"math"
	"slices"
	"testing"
	"time"
)

// TestPartitionCreateSQL 父表用 ATTACH 挂，不用 PARTITION OF；分区名是分界那天的日期，东八区零点得到当地日期。
func TestPartitionCreateSQL(t *testing.T) {
	table := PartitionedTable{Schema: `"public"`, Name: "chat_message"}
	want := `CREATE TABLE "public"."chat_message_20261222" (LIKE "public"."chat_message" INCLUDING DEFAULTS); ` +
		`ALTER TABLE "public"."chat_message" ATTACH PARTITION "public"."chat_message_20261222" FOR VALUES FROM (1797897600) TO (1800489600)`
	if got := table.createSQL(span{1797897600, 1800489600}); got != want {
		t.Fatalf("\n got  %s\n want %s", got, want)
	}
	east8 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.FixedZone("", 8*3600))
	if got := table.partitionName(east8.Unix()); got != "chat_message_20261222" {
		t.Errorf("东八区零点应该用当地日期，实际 %s", got)
	}
}

// TestMissingPartitions 缺哪些分区。时间都用"第几天"写，from / to 是这一天里的某一秒。
func TestMissingPartitions(t *testing.T) {
	const noStart = -1
	for _, tc := range []struct {
		name        string
		days, start int64
		existing    []span
		from, to    int64
		want        []span
	}{
		{"第一次，从 from 那天开始", 30, noStart, nil, 100, 190, []span{{100, 130}, {130, 160}, {160, 190}, {190, 220}}},
		{"第一次，只要一天", 30, noStart, nil, 100, 100, []span{{100, 130}}},
		{"第一次，按 start 对齐", 7, 3, nil, 100, 101, []span{{94, 101}, {101, 108}}},
		{"第一次，from 早于 start", 7, 50, nil, 40, 50, []span{{36, 43}, {43, 50}, {50, 57}}},
		{"都有了", 30, noStart, []span{{100, 130}, {130, 160}}, 100, 159, nil},
		{"往后接", 30, noStart, []span{{100, 130}}, 110, 140, []span{{130, 160}}},
		{"改了 days，新的按新的天数", 7, noStart, []span{{100, 130}, {130, 160}}, 110, 170, []span{{160, 167}, {167, 174}}},
		{"已有分区之后 start 不起作用", 7, 3, []span{{100, 130}}, 130, 130, []span{{130, 137}}},
		{"停了很久，跳过的不建，分界不变", 30, noStart, []span{{100, 130}}, 200, 200, []span{{190, 220}}},
		{"往前补旧数据", 30, noStart, []span{{100, 130}}, 45, 110, []span{{40, 70}, {70, 100}}},
		{"中间的空档，最后一段裁短", 7, noStart, []span{{100, 110}, {120, 130}}, 105, 125, []span{{110, 117}, {117, 120}}},
		{"空档里只要一段", 2, noStart, []span{{100, 110}, {120, 130}}, 115, 115, []span{{114, 116}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secs := func(days []span) (out []span) {
				for _, s := range days {
					out = append(out, span{s.from * daySeconds, s.to * daySeconds})
				}
				return out
			}
			table := PartitionedTable{Name: "msg", Days: int(tc.days)}
			if tc.start != noStart {
				table.Start = time.Unix(tc.start*daySeconds, 0)
			}
			from, to := tc.from*daySeconds+3600, tc.to*daySeconds+7200
			existing := secs(tc.existing)
			got := table.missing(existing, from, to)
			if !slices.Equal(got, secs(tc.want)) {
				t.Fatalf("期望 %v，实际 %v", secs(tc.want), got)
			}
			// 建完再算一次：什么都不缺
			all := append(slices.Clone(existing), got...)
			slices.SortFunc(all, func(a, b span) int { return cmp.Compare(a.from, b.from) })
			if again := table.missing(all, from, to); again != nil {
				t.Errorf("建完应该什么都不缺，实际 %v", again)
			}
		})
	}
}

// TestCheckPartitionRange 传成毫秒、ticks、MaxInt64，或者写反时 panic；一秒的范围、从 0 开始都可以。
func TestCheckPartitionRange(t *testing.T) {
	now := time.Now()
	sec, ticks := now.Unix(), now.UnixNano()/100+621355968000000000
	for _, r := range [][2]int64{{sec - 1, now.UnixMilli()}, {now.UnixMilli(), now.UnixMilli()}, {ticks - 1, ticks}, {sec, math.MaxInt64}, {now.UnixMilli(), sec}} {
		mustPanic(t, "is not unix seconds", func() { CheckPartitionRange("msg", r[0], r[1]) })
	}
	mustPanic(t, "range is reversed", func() { CheckPartitionRange("msg", sec, sec-1) })
	mustPanic(t, "range is reversed", func() { byUid().Between(`"at"`, sec, sec-1) })

	CheckPartitionRange("msg", sec, sec)
	CheckPartitionRange("msg", 0, sec)
	CheckPartitionRange("msg", 0, time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC).Unix())
}

// TestCreatePartitionsRejectsBadRange 零值时间、写反的范围是误用，当场 panic（零值会算出几万个分区）。
func TestCreatePartitionsRejectsBadRange(t *testing.T) {
	now := time.Now()
	for _, r := range [][2]time.Time{{{}, now}, {now, {}}, {now, now.Add(-time.Second)}} {
		mustPanic(t, "bad time range", func() {
			CreatePartitions(t.Context(), nil, PartitionedTable{Name: "chat_message"}, r[0], r[1])
		})
	}
}
