package req2ndprocess

import (
	"context"
	"database/sql"
	s "strings"
	"sync"
	"time"

	"webagent/src/config"
	"webagent/src/databasepool"
)

const maxCopyRetries = 5

const insColumn = `
	MSGID,
	AD_FLAG,
	BUTTON1,
	BUTTON2,
	BUTTON3,
	BUTTON4,
	BUTTON5,
	IMAGE_LINK,
	IMAGE_URL,
	MESSAGE_TYPE,
	MSG,
	MSG_SMS,
	ONLY_SMS,
	P_COM,
	P_INVOICE,
	PHN,
	PROFILE,
	REG_DT,
	REMARK1,
	REMARK2,
	REMARK3,
	REMARK4,
	REMARK5,
	RESERVE_DT,
	S_CODE,
	SMS_KIND,
	SMS_LMS_TIT,
	SMS_SENDER,
	TMPL_ID,
	WIDE,
	SUPPLEMENT,
	PRICE,
	CURRENCY_TYPE,
	group_no,
	TITLE,
	HEADER,
	ATT_ITEMS,
	CAROUSEL,
	ATT_COUPON,
	KIND,
	ATTACHMENTS`

func Process(ctx context.Context) {
	config.Stdlog.Println("req2ndprocess - 프로세스 시작")
	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			config.Stdlog.Println("req2ndprocess - process가 15초 후에 종료")
			time.Sleep(15 * time.Second)
			config.Stdlog.Println("req2ndprocess - process 종료 완료")
			return
		default:
			wg.Add(1)
			go resProcess(ctx, &wg)
			wg.Wait()
		}
	}
}

func resProcess(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()
	defer func() {
		if r := recover(); r != nil {
			config.Stdlog.Println("req2ndprocess - panic 발생 원인 : ", r)
			if err, ok := r.(error); ok && s.Contains(err.Error(), "connection refused") {
				for {
					select {
					case <-ctx.Done():
						return
					default:
					}
					config.Stdlog.Println("req2ndprocess - send ping to DB")
					if databasepool.DB.Ping() == nil {
						break
					}
					time.Sleep(10 * time.Second)
				}
			}
		}
	}()

	db := databasepool.DB
	conf := config.Conf
	stdlog := config.Stdlog

	// 대상 존재 여부만 빠르게 확인 (LIMIT 1)
	reqquery := "SELECT 1 FROM " + conf.REQTABLE2 + " WHERE remark3 = 'Y' LIMIT 1"

	var dummy int
	err := db.QueryRowContext(ctx, reqquery).Scan(&dummy)
	if err == sql.ErrNoRows {
		time.Sleep(100 * time.Millisecond)
		return
	}
	if err != nil {
		stdlog.Println("req2ndprocess - Result Table2 조회 중 오류 발생 :", err)
		time.Sleep(5 * time.Second)
		return
	}

	stdlog.Println("req2ndprocess - 2ND 테이블에서 Req 로 복사 시작")

	for attempt := 1; attempt <= maxCopyRetries; attempt++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		upp, insp, upn, err := copyBatchTx(ctx, db, conf.REQTABLE1, conf.REQTABLE2)
		if err != nil {
			stdlog.Printf("req2ndprocess - 복사 트랜잭션 오류 (시도 %d/%d): %v\n", attempt, maxCopyRetries, err)
			time.Sleep(1 * time.Second)
			continue
		}

		if upp == 0 {
			// remark3='Y' 건이 아직 REQTABLE1에 남아있어 복사 대기 중인 상태 -> Busy-Wait 방지
			time.Sleep(500 * time.Millisecond)
			break
		}

		stdlog.Println("req2ndprocess - 2ND 테이블에서 Req 로 복사 끝 - Update P / Insert / Update N : ", upp, insp, upn)
		break
	}
}

func copyBatchTx(ctx context.Context, db *sql.DB, reqTable1, reqTable2 string) (int64, int64, int64, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, 0, 0, err
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// 1. Y -> P 업데이트 (REQTABLE1에 원본이 없는 건만 대상)
	updatePSql := "update " + reqTable2 + " as t2 set t2.remark3 = 'P' where t2.remark3 = 'Y' and not exists (select 1 from " + reqTable1 + " as t1 where t1.msgid = replace(t2.msgid, 'AT', ''))"
	resp, err := tx.ExecContext(ctx, updatePSql)
	if err != nil {
		return 0, 0, 0, err
	}
	upp, _ := resp.RowsAffected()

	// 갱신 대상이 없으면 불필요한 INSERT/UPDATE 생략 후 즉시 롤백
	if upp == 0 {
		return 0, 0, 0, nil
	}

	// 2. 2ND -> REQ 복사 (Insert)
	insSql := `
		insert into ` + reqTable1 + `(` + insColumn + `)
		select ` + insColumn + `
		from ` + reqTable2 + `
		where remark3 = 'P'`
	resins, err := tx.ExecContext(ctx, insSql)
	if err != nil {
		return 0, 0, 0, err
	}
	insp, _ := resins.RowsAffected()

	// 3. P -> N 업데이트
	updateNSql := "update " + reqTable2 + " set remark3 = 'N' where remark3 = 'P'"
	resn, err := tx.ExecContext(ctx, updateNSql)
	if err != nil {
		return 0, 0, 0, err
	}
	upn, _ := resn.RowsAffected()

	// 4. 트랜잭션 최종 커밋
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	committed = true

	return upp, insp, upn, nil
}