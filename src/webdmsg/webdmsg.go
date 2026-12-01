package webdmsg

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	s "strings"
	"sync"
	"time"

	"webagent/src/baseprice"
	"webagent/src/config"
	"webagent/src/databasepool"

	_ "github.com/go-sql-driver/mysql"
)

const webDBatchSize = 1000

var validIdentReg = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

type webDGroupTarget struct {
	mstID          string
	memID          string
	memUserID      string
	mstSentVoucher string
}

type webDMsgRow struct {
	smtntMsgID string
	msgResult  string
	phoneNo    string
	msgType    string
	fileCount  int16
	sentKey    string
	userID     string
	cbMsgID    string
}

func Process(ctx context.Context) {
	config.Stdlog.Println("SMTNT MSG (WEB D) - 결과 처리 프로세스 시작")
	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			config.Stdlog.Println("SMTNT MSG (WEB D) - process가 15초 후에 종료")
			time.Sleep(15 * time.Second)
			config.Stdlog.Println("SMTNT MSG (WEB D) - process 종료 완료")
			return
		default:
			t := time.Now()
			if t.Day() <= 3 {
				wg.Add(1)
				go msgProcess(ctx, &wg, true)
			}

			wg.Add(1)
			go msgProcess(ctx, &wg, false)
			wg.Wait()
		}
	}
}

func msgProcess(ctx context.Context, wg *sync.WaitGroup, pastFlag bool) {
	defer wg.Done()
	defer func() {
		if r := recover(); r != nil {
			config.Stdlog.Println("SMTNT MSG (WEB D) - panic 발생 원인 : ", r)
			if err, ok := r.(error); ok && s.Contains(err.Error(), "connection refused") {
				for {
					select {
					case <-ctx.Done():
						return
					default:
					}
					config.Stdlog.Println("SMTNT MSG (WEB D) - send ping to DB")
					if databasepool.DB.Ping() == nil {
						break
					}
					time.Sleep(10 * time.Second)
				}
			}
		}
	}()

	db := databasepool.DB
	stdlog := config.Stdlog
	errlog := config.Stdlog

	t := time.Now()
	if pastFlag {
		t = t.Add(-96 * time.Hour)
	}
	monthStr := fmt.Sprintf("%d%02d", t.Year(), t.Month())
	smsTable := "Msg_Log_" + monthStr

	// 발송 6시간 지난 메시지는 응답과 상관 없이 성공 처리 (당월 워커에서만 1회 실행해 경합 방지)
	if !pastFlag {
		const checkTimeoutSql = `
			SELECT 1
			FROM Msg_Tran
			WHERE Status = '2'
			  AND Msg_Type IN (4, 6)
			  AND date_add(Send_Time, interval 6 HOUR) < now()
			  AND Etc3 IS NOT NULL
			  AND Etc2 NOT LIKE 'khug%'
			LIMIT 1`

		var dummy int
		err1 := db.QueryRowContext(ctx, checkTimeoutSql).Scan(&dummy)
		if err1 != nil && err1 != sql.ErrNoRows {
			errlog.Println("SMTNT MSG (WEB D) - Msg_Tran 조회 중 오류 발생 :", err1)
			time.Sleep(5 * time.Second)
			return
		}
		if err1 == nil {
			const updTimeoutSql = `
				UPDATE Msg_Tran
				SET Status = 3, Result = 0, Telecom = '000', Delivery_Time = now(), Result_Time = now()
				WHERE Status = '2'
				  AND Msg_Type IN (4, 6)
				  AND date_add(Send_Time, interval 6 HOUR) < now()
				  AND Etc3 IS NOT NULL
				  AND Etc2 NOT LIKE 'khug%'`
			if _, err := db.ExecContext(ctx, updTimeoutSql); err != nil {
				errlog.Println("SMTNT MSG (WEB D) - Msg_Tran 6시간 경과 업데이트 오류 :", err)
			}
		}
	}

	// 처리 대상 존재 여부만 빠르게 확인
	tickSql := `
		SELECT 1
		FROM ` + smsTable + ` a
		INNER JOIN cb_wt_msg_sent b ON a.Etc3 = b.mst_id
		WHERE a.Status = '3'
		  AND a.Msg_Type IN (4, 6)
		  AND a.Etc4 IS NULL
		LIMIT 1`

	var dummy int
	cnterr := db.QueryRowContext(ctx, tickSql).Scan(&dummy)
	if cnterr == sql.ErrNoRows {
		time.Sleep(100 * time.Millisecond)
		return
	}
	if cnterr != nil {
		errlog.Println("SMTNT MSG (WEB D) -", smsTable, "Table - select error :", cnterr.Error())
		if s.Contains(cnterr.Error(), "1146") {
			_, _ = db.Exec("CREATE TABLE IF NOT EXISTS " + smsTable + " LIKE Msg_Tran")
			stdlog.Println("SMTNT MSG (WEB D) -", smsTable, "생성 !!")
		}
		time.Sleep(10 * time.Second)
		return
	}

	// 대상 그룹 목록을 먼저 메모리에 적재 후 즉시 커넥션 반환
	groupQuery := `
		SELECT DISTINCT
			a.Etc3,
			b.mst_mem_id AS mem_id,
			(SELECT mem_userid FROM cb_member cm WHERE cm.mem_id = b.mst_mem_id) AS mem_userid,
			b.mst_sent_voucher
		FROM ` + smsTable + ` a
		INNER JOIN cb_wt_msg_sent b ON a.Etc3 = b.mst_id
		WHERE a.Status = '3'
		  AND a.Msg_Type IN (4, 6)
		  AND a.Etc4 IS NULL`

	groupRows, err := db.QueryContext(ctx, groupQuery)
	if err != nil {
		errlog.Println("SMTNT MSG (WEB D) - 그룹 조회 중 오류 발생 :", err)
		if s.Contains(err.Error(), "1146") {
			_, _ = db.Exec("CREATE TABLE IF NOT EXISTS " + smsTable + " LIKE Msg_Tran")
			stdlog.Println("SMTNT MSG (WEB D) -", smsTable, "생성 !!")
		}
		return
	}

	targets := make([]webDGroupTarget, 0, 16)
	for groupRows.Next() {
		var mstID, memID, memUserID, mstSentVoucher sql.NullString
		if scanErr := groupRows.Scan(&mstID, &memID, &memUserID, &mstSentVoucher); scanErr != nil {
			errlog.Println("SMTNT MSG (WEB D) - groupRows scan 오류 :", scanErr)
			continue
		}
		targets = append(targets, webDGroupTarget{
			mstID:          mstID.String,
			memID:          memID.String,
			memUserID:      memUserID.String,
			mstSentVoucher: mstSentVoucher.String,
		})
	}
	if rErr := groupRows.Err(); rErr != nil {
		errlog.Println("SMTNT MSG (WEB D) - groupRows.Err :", rErr)
	}
	_ = groupRows.Close()

	for _, target := range targets {
		processWebDGroup(ctx, db, smsTable, target)
	}
}

func processWebDGroup(ctx context.Context, db *sql.DB, smsTable string, target webDGroupTarget) {
	conf := config.Conf
	stdlog := config.Stdlog
	errlog := config.Stdlog

	if !validIdentReg.MatchString(target.memUserID) {
		errlog.Println("SMTNT MSG (WEB D) - 유효하지 않은 mem_userid :", target.memUserID)
		return
	}

	cprice := baseprice.GetPrice(db, target.memID, errlog)

	smsQuery := `
		SELECT SQL_NO_CACHE
			a.Msg_Id,
			a.Result,
			a.Phone_No,
			a.Msg_Type,
			a.File_Count,
			b.mst_id AS REMARK4,
			(SELECT mem_userid FROM cb_member cm WHERE cm.mem_id = b.mst_mem_id) AS mem_userid,
			b.mst_mem_id AS mem_id,
			a.Etc1 AS cb_msg_id
		FROM ` + smsTable + ` a
		INNER JOIN cb_wt_msg_sent b ON a.Etc3 = b.mst_id
		WHERE a.Status = '3'
		  AND a.Msg_Type IN (4, 6)
		  AND a.Etc4 IS NULL
		  AND a.Etc3 = ?`

	rows, err := db.QueryContext(ctx, smsQuery, target.mstID)
	if err != nil {
		errlog.Println("SMTNT MSG (WEB D) - 상세 조회 중 오류 발생 (mst_id:", target.mstID, ") :", err)
		return
	}

	// 커서를 먼저 모두 읽고 닫은 뒤 트랜잭션을 시작 (읽기/쓰기 커넥션 동시 점유 및 데드락 방지)
	msgRows := make([]webDMsgRow, 0, 256)
	for rows.Next() {
		var (
			smtntMsgID, msgResult, phoneNo, msgType, sentKey, userID, memID, cbMsgID sql.NullString
			fileCount                                                                sql.NullInt16
		)
		if scanErr := rows.Scan(&smtntMsgID, &msgResult, &phoneNo, &msgType, &fileCount, &sentKey, &userID, &memID, &cbMsgID); scanErr != nil {
			errlog.Println("SMTNT MSG (WEB D) - rows.Scan 오류 :", scanErr)
			continue
		}
		msgRows = append(msgRows, webDMsgRow{
			smtntMsgID: smtntMsgID.String,
			msgResult:  msgResult.String,
			phoneNo:    phoneNo.String,
			msgType:    msgType.String,
			fileCount:  fileCount.Int16,
			sentKey:    sentKey.String,
			userID:     userID.String,
			cbMsgID:    cbMsgID.String,
		})
	}
	if rErr := rows.Err(); rErr != nil {
		errlog.Println("SMTNT MSG (WEB D) - rows.Err (mst_id:", target.mstID, ") :", rErr)
	}
	_ = rows.Close()

	if len(msgRows) == 0 {
		return
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		errlog.Println("SMTNT MSG (WEB D) - 트랜잭션 시작 중 오류 발생 :", err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	amtinsstr := "insert into cb_amt_" + target.memUserID +
		"(amt_datetime, amt_kind, amt_amount, amt_memo, amt_reason, amt_payback, amt_admin) values %s"

	amtsStrs := make([]string, 0, webDBatchSize)
	amtsValues := make([]interface{}, 0, webDBatchSize*6)
	upmsgids := make([]interface{}, 0, webDBatchSize)

	msgerrcnt := 0
	msgcnt := len(msgRows)
	sentKey := target.mstID
	startTime := time.Now().Format("15:04:05")

	for i := range msgRows {
		r := &msgRows[i]
		if r.sentKey != "" {
			sentKey = r.sentKey
		}

		var message, result string
		if r.msgResult != "0" && conf.REFUND {
			msgerrcnt++
			message = r.msgResult
			result = "N"

			amt, memo, payback, adminAmt := calcWebDRefund(cprice, r.msgType, r.fileCount, target.mstSentVoucher)
			amtsStrs = append(amtsStrs, "(now(),?,?,?,?,?,?)")
			amtsValues = append(amtsValues, "3", amt, memo, r.cbMsgID+r.phoneNo, payback, adminAmt)
		} else {
			message = "웹(D) 성공"
			result = "Y"
		}

		if validIdentReg.MatchString(r.userID) {
			if _, err := tx.ExecContext(ctx,
				"update cb_msg_"+r.userID+" set MESSAGE_TYPE = 'tn', MESSAGE = ?, RESULT = ? where remark4 = ? and msgid = ?",
				message, result, r.sentKey, r.cbMsgID,
			); err != nil {
				errlog.Println("SMTNT MSG (WEB D) - cb_msg 업데이트 오류 :", err)
			}
		}

		upmsgids = append(upmsgids, r.smtntMsgID)

		if len(upmsgids) >= webDBatchSize {
			flushWebDLogUpdate(ctx, tx, smsTable, upmsgids, errlog)
			upmsgids = upmsgids[:0]
		}

		if len(amtsStrs) >= webDBatchSize {
			flushWebDAmtInsert(ctx, tx, amtinsstr, amtsStrs, amtsValues, errlog)
			amtsStrs = amtsStrs[:0]
			amtsValues = amtsValues[:0]
		}
	}

	if len(upmsgids) > 0 {
		flushWebDLogUpdate(ctx, tx, smsTable, upmsgids, errlog)
	}
	if len(amtsStrs) > 0 {
		flushWebDAmtInsert(ctx, tx, amtinsstr, amtsStrs, amtsValues, errlog)
	}

	if _, err := tx.ExecContext(ctx,
		"update cb_wt_msg_sent set mst_err_tnt = ifnull(mst_err_tnt,0) + ?, mst_tnt = ifnull(mst_tnt,0) + ?, mst_wait = mst_wait - ? where mst_id = ?",
		msgerrcnt, msgcnt-msgerrcnt, msgcnt, sentKey,
	); err != nil {
		errlog.Println("SMTNT MSG (WEB D) - cb_wt_msg_sent 업데이트 오류 :", err)
		return
	}

	if err := tx.Commit(); err != nil {
		errlog.Println("SMTNT MSG (WEB D) - 트랜잭션 커밋 오류 :", err)
		return
	}
	committed = true

	stdlog.Printf("SMTNT MSG (WEB D) - ( %s ) WEB(D) MSG 처리 - %s : %d \n", startTime, sentKey, msgcnt)
}

func calcWebDRefund(cprice baseprice.BasePrice, msgType string, fileCount int16, voucher string) (amount float64, memo string, payback float64, adminAmt float64) {
	var vPrice, cPrice, pPrice, bPrice float64
	if msgType == "4" {
		vPrice, cPrice, pPrice, bPrice = cprice.V_price_tnt_sms.Float64, cprice.C_price_tnt_sms.Float64, cprice.P_price_tnt_sms.Float64, cprice.B_price_tnt_sms.Float64
	} else if fileCount > 0 {
		vPrice, cPrice, pPrice, bPrice = cprice.V_price_tnt_mms.Float64, cprice.C_price_tnt_mms.Float64, cprice.P_price_tnt_mms.Float64, cprice.B_price_tnt_mms.Float64
	} else {
		vPrice, cPrice, pPrice, bPrice = cprice.V_price_tnt.Float64, cprice.C_price_tnt.Float64, cprice.P_price_tnt.Float64, cprice.B_price_tnt.Float64
	}

	adminAmt = bPrice * -1
	if s.EqualFold(voucher, "V") {
		return vPrice, "웹(D) 발송실패 환불,바우처", (vPrice - pPrice) * -1, adminAmt
	}
	memo = "웹(D) 발송실패 환불"
	if s.EqualFold(voucher, "B") {
		memo = "웹(D) 발송실패 환불,보너스"
	}
	return cPrice, memo, (cPrice - pPrice) * -1, adminAmt
}

func flushWebDLogUpdate(ctx context.Context, tx *sql.Tx, smsTable string, ids []interface{}, errlog interface{ Println(...interface{}) }) {
	placeholders := s.Repeat("?,", len(ids)-1) + "?"
	query := "update " + smsTable + " set Etc4 = '1' where Msg_Id in (" + placeholders + ")"
	if _, err := tx.ExecContext(ctx, query, ids...); err != nil {
		errlog.Println("SMTNT MSG (WEB D) -", smsTable, "Table Update 처리 중 오류 발생 :", err)
	}
}

func flushWebDAmtInsert(ctx context.Context, tx *sql.Tx, queryFmt string, strs []string, values []interface{}, errlog interface{ Println(...interface{}) }) {
	stmt := fmt.Sprintf(queryFmt, s.Join(strs, ","))
	if _, err := tx.ExecContext(ctx, stmt, values...); err != nil {
		errlog.Println("SMTNT MSG (WEB D) - AMT Table Insert 처리 중 오류 발생 :", err.Error())
	}
}