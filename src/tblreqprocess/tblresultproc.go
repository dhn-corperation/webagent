package tblreqprocess

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	s "strings"
	"sync"
	"time"

	"webagent/src/baseprice"
	"webagent/src/config"
	"webagent/src/databasepool"
)

// 나노 -> grs
// LGU -> nas
// 오샷, JJ -> smt
// RCS -> rcs, nrc
// SMTNT -> tnt

const (
	tblBatchSize = 1000
	at2ndBatch   = 100
)

var validTableIdent = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

var BMMESSAGETYPE = map[string]string{
	"B1": "TEXT", "B2": "IMAGE", "B3": "WIDE", "B4": "WIDE_ITEM_LIST",
	"B5": "CAROUSEL_FEED", "B6": "PREMIUM_VIDEO", "B7": "COMMERCE", "B8": "CAROUSEL_COMMERCE", "B9": "CATALOG",
	"C1": "TEXT", "C2": "IMAGE", "C3": "WIDE", "C4": "WIDE_ITEM_LIST",
	"C5": "CAROUSEL_FEED", "C6": "PREMIUM_VIDEO", "C7": "COMMERCE", "C8": "CAROUSEL_COMMERCE", "C9": "CATALOG",
	"D1": "TEXT", "D2": "IMAGE", "D3": "WIDE", "D4": "WIDE_ITEM_LIST",
	"D5": "CAROUSEL_FEED", "D6": "PREMIUM_VIDEO", "D7": "COMMERCE", "D8": "CAROUSEL_COMMERCE", "D9": "CATALOG",
	"E1": "TEXT", "E2": "IMAGE", "E3": "WIDE", "E4": "WIDE_ITEM_LIST",
	"E5": "CAROUSEL_FEED", "E6": "PREMIUM_VIDEO", "E7": "COMMERCE", "E8": "CAROUSEL_COMMERCE", "E9": "CATALOG",
	"F1": "TEXT", "F2": "IMAGE", "F3": "WIDE", "F4": "WIDE_ITEM_LIST",
	"F5": "CAROUSEL_FEED", "F6": "PREMIUM_VIDEO", "F7": "COMMERCE", "F8": "CAROUSEL_COMMERCE", "F9": "CATALOG",
}

type sendKeyTarget struct {
	resSendKey string
	username   string
	userMemID  string
	gSmsSender string
}

type rcsMeta struct {
	loaded   bool
	template string
	kind     string
	btns     string
	body     string
	brandKey string
	platform string
	brandID  string
}

func Process(ctx context.Context) {
	config.Stdlog.Println("tblresultproc - 프로세스 시작")
	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			config.Stdlog.Println("tblresultproc - process가 15초 후에 종료")
			time.Sleep(15 * time.Second)
			config.Stdlog.Println("tblresultproc - process 종료 완료")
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
			config.Stdlog.Println("tblresultproc - panic 발생 원인 : ", r)
			if err, ok := r.(error); ok && s.Contains(err.Error(), "connection refused") {
				for {
					config.Stdlog.Println("tblresultproc - send ping to DB")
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
	errlog := config.Stdlog
	reserveFormat := time.Now().Format("20060102150405")

	// 1. 미처리 건 존재 여부만 빠르게 확인 (LIMIT 1)
	tickSql := `
		SELECT 1
		FROM ` + conf.RESULTTABLE + `
		WHERE (remark3 IS NOT NULL AND reserve_dt < ?)
		   OR (remark3 IS NOT NULL AND kind = 'F')
		LIMIT 1`

	var dummy int
	cnterr := db.QueryRowContext(ctx, tickSql, reserveFormat).Scan(&dummy)
	if cnterr == sql.ErrNoRows {
		time.Sleep(500 * time.Millisecond)
		return
	}
	if cnterr != nil {
		errlog.Println("tblresultproc -", conf.RESULTTABLE, "Table - select error : ", cnterr.Error())
		time.Sleep(10 * time.Second)
		return
	}

	// 2. 처리 대상 sendkey 목록을 먼저 메모리에 적재 후 즉시 커넥션 반환
	resquery := `
		SELECT DISTINCT
			trr.REMARK4 AS ressendkey,
			cm.mem_userid AS username,
			cm.mem_id AS user_mem_id,
			trr.sms_sender AS gsms_sender
		FROM ` + conf.RESULTTABLE + ` trr
		INNER JOIN cb_member cm ON trr.remark2 = cm.mem_id
		WHERE (trr.remark3 IS NOT NULL AND trr.reserve_dt < ?)
		   OR (trr.remark3 IS NOT NULL AND trr.kind = 'F')`

	resrows, err := db.QueryContext(ctx, resquery, reserveFormat)
	if err != nil {
		errlog.Println("tblresultproc - Result Table 처리 중 오류 발생 :", err)
		time.Sleep(500 * time.Millisecond)
		return
	}

	targets := make([]sendKeyTarget, 0, 16)
	for resrows.Next() {
		var ressendkey, username, usermemID, gsmsSender sql.NullString
		if scanErr := resrows.Scan(&ressendkey, &username, &usermemID, &gsmsSender); scanErr != nil {
			errlog.Println("tblresultproc - resrows scan error :", scanErr)
			continue
		}
		targets = append(targets, sendKeyTarget{
			resSendKey: ressendkey.String,
			username:   username.String,
			userMemID:  usermemID.String,
			gSmsSender: gsmsSender.String,
		})
	}
	if rErr := resrows.Err(); rErr != nil {
		errlog.Println("tblresultproc - resrows.Err :", rErr)
	}
	_ = resrows.Close() // 내부 루프 진입 전 커넥션 즉시 반환

	// 3. 각 sendkey를 독립 함수로 처리 (함수 종료 시마다 rows.Close() 및 슬라이스 자동 해제)
	for _, target := range targets {
		processSendKey(ctx, db, target)
	}

	// 4. 2차 알림톡 2일 지난 건 정리 (키별 반복 대신 사이클당 1회 실행)
	if len(targets) > 0 {
		delSql := "delete a from " + conf.REQTABLE2 +
			" a where ((a.reserve_dt < DATE_FORMAT(ADDDATE(now(), INTERVAL -2 DAY), '%Y%m%d%H%i%S') and a.reserve_dt <> '00000000000000')" +
			" or (a.REG_DT < ADDDATE(now(), INTERVAL -2 DAY) and a.reserve_dt = '00000000000000'))"
		if _, err := db.Exec(delSql); err != nil {
			errlog.Println("tblresultproc - REQTABLE2 오래된 데이터 삭제 오류 :", err)
		}
	}
}

func processSendKey(ctx context.Context, db *sql.DB, target sendKeyTarget) {
	conf := config.Conf
	stdlog := config.Stdlog
	errlog := config.Stdlog

	if !validTableIdent.MatchString(target.username) {
		errlog.Println("tblresultproc - 유효하지 않은 username 테이블명 :", target.username)
		return
	}

	resultsql := `
		select SQL_NO_CACHE
			msgid, ad_flag, button1, button2, button3, button4, button5,
			code, image_link, image_url, kind, message, message_type,
			msg, msg_sms, only_sms, p_com, p_invoice, phn, profile,
			reg_dt, remark1, remark2, remark3, remark4, remark5,
			res_dt, reserve_dt, result, s_code, sms_kind, sms_lms_tit,
			case when b.mem_input_sender_flag = 'Y' then replace(b.mem_input_sender, '-', '') else a.sms_sender end as sms_sender,
			sync, tmpl_id, wide, supplement, price, currency_type,
			b.mem_userid, b.mem_id, b.mem_level, b.mem_phn_agent, b.mem_sms_agent,
			b.mem_2nd_send, b.mem_lp_flag,
			(select mst_mms_content from cb_wt_msg_sent wms where wms.mst_id = a.remark4) as mms_id,
			(select mst_type2 from cb_wt_msg_sent wms where wms.mst_id = a.remark4) as mst_type2,
			(select mst_type3 from cb_wt_msg_sent wms where wms.mst_id = a.remark4) as mst_type3,
			(select mst_2nd_alim from cb_wt_msg_sent wms where wms.mst_id = a.remark4) as mst_2nd_alim,
			(select count(1) as msgcnt from cb_msg_` + target.username + ` cbmsg where cbmsg.msgid = a.msgid) as msgcnt,
			(SELECT mi.origin1_path FROM cb_wt_msg_sent wms INNER join cb_mms_images mi ON wms.mst_mms_content = mi.mms_id AND wms.mst_mem_id = mi.mem_id WHERE length(mst_mms_content) > 5 AND wms.mst_id = a.remark4) as mms_file1,
			(SELECT mi.origin2_path FROM cb_wt_msg_sent wms INNER join cb_mms_images mi ON wms.mst_mms_content = mi.mms_id AND wms.mst_mem_id = mi.mem_id WHERE length(mst_mms_content) > 5 AND wms.mst_id = a.remark4) as mms_file2,
			(SELECT mi.origin3_path FROM cb_wt_msg_sent wms INNER join cb_mms_images mi ON wms.mst_mms_content = mi.mms_id AND wms.mst_mem_id = mi.mem_id WHERE length(mst_mms_content) > 5 AND wms.mst_id = a.remark4) as mms_file3,
			(select count(1) as vancnt from cb_block_lists cbl where cbl.sender = ? AND cbl.phn = CONCAT('0', SUBSTR(a.phn, 3, 20))) AS vancnt,
			(select mst_sent_voucher from cb_wt_msg_sent wms where wms.mst_id = a.remark4) as mst_sent_voucher,
			b.mem_rcs_send, b.mem_rcs_send2, b.mem_rcs_send3, b.mem_rcs_send4
		from ` + conf.RESULTTABLE + ` a
		inner join cb_member b on b.mem_id = a.REMARK2
		where a.remark3 is not null
		  and a.remark4 = ?`

	rows, err := db.QueryContext(ctx, resultsql, target.gSmsSender, target.resSendKey)
	if err != nil {
		errlog.Println("tblresultproc - Result Table 조회 중 오류 발생 (sendkey:", target.resSendKey, ") :", err)
		time.Sleep(500 * time.Millisecond)
		return
	}
	defer rows.Close()

	cprice := baseprice.GetPrice(db, target.userMemID, errlog)

	insstr := `insert IGNORE into cb_msg_` + target.username + `(
		MSGID, AD_FLAG, BUTTON1, BUTTON2, BUTTON3, BUTTON4, BUTTON5,
		CODE, IMAGE_LINK, IMAGE_URL, KIND, MESSAGE, MESSAGE_TYPE,
		MSG, MSG_SMS, ONLY_SMS, P_COM, P_INVOICE, PHN, PROFILE,
		REG_DT, REMARK1, REMARK2, REMARK3, REMARK4, REMARK5,
		RES_DT, RESERVE_DT, RESULT, S_CODE, SMS_KIND, SMS_LMS_TIT,
		SMS_SENDER, SYNC, TMPL_ID, mem_userid, wide) values %s`

	amtinsstr := `insert into cb_amt_` + target.username + `(
		amt_datetime, amt_kind, amt_amount, amt_memo, amt_reason, amt_payback, amt_admin) values %s`

	const (
		ftListIns   = "insert IGNORE into cb_friend_list(mem_id, phn, last_send_date) values %s"
		osSmsIns    = "insert into OShotSMS(Sender,Receiver,Msg,URL,ReserveDT,TimeoutDT,SendResult,mst_id,cb_msg_id,IdentityCode) values %s"
		osMmsIns    = "insert into OShotMMS(MsgGroupID,Sender,Receiver,Subject,Msg,ReserveDT,TimeoutDT,SendResult,File_Path1,File_Path2,File_Path3,mst_id,cb_msg_id,IdentityCode) values %s"
		lguSmsIns   = "insert into LG_SC_TRAN(TR_SENDDATE,TR_PHONE,TR_CALLBACK, TR_MSG, TR_ETC1, TR_ETC2, TR_ETC3, TR_KISAORIGCODE) values %s"
		lguMmsIns   = "insert into LG_MMS_MSG(SUBJECT, PHONE, CALLBACK, REQDATE, MSG, FILE_CNT, FILE_PATH1, FILE_PATH2, FILE_PATH3, ETC1, ETC2, ETC3, KISA_ORIGCODE) values %s"
		nnSmsIns    = "insert into SMS_MSG(TR_CALLBACK,TR_PHONE,TR_MSG,TR_SENDDATE,TR_SENDSTAT,TR_MSGTYPE,TR_ETC9,TR_ETC10,TR_IDENTIFICATION_CODE,TR_ETC8) values %s"
		nnMmsIns    = "insert into MMS_MSG(CALLBACK,PHONE,SUBJECT,MSG,REQDATE,STATUS,FILE_CNT,FILE_PATH1,FILE_PATH2,FILE_PATH3,ETC9,ETC10,IDENTIFICATION_CODE,ETC8) values %s"
		nnLpSmsIns  = "insert into SMS_MSG_G(TR_CALLBACK,TR_PHONE,TR_MSG,TR_SENDDATE,TR_SENDSTAT,TR_MSGTYPE,TR_ETC9,TR_ETC10,TR_IDENTIFICATION_CODE,TR_ETC8) values %s"
		nnLpMmsIns  = "insert into MMS_MSG_G(CALLBACK,PHONE,SUBJECT,MSG,REQDATE,STATUS,FILE_CNT,FILE_PATH1,FILE_PATH2,FILE_PATH3,ETC9,ETC10,IDENTIFICATION_CODE,ETC8) values %s"
		tntSmsIns   = "insert into Msg_Tran(Phone_No,Callback_No,Msg_Type,Send_Time,Save_Time,Message,Reseller_Code,Etc1,Etc2,Etc3) values %s"
		tntMmsIns   = "insert into Msg_Tran(Phone_No,Callback_No,Msg_Type,Send_Time,Save_Time,Subject,Message,File_Count,File_Type1,File_Type2,File_Type3,File_Name1,File_Name2,File_Name3,Reseller_Code,Etc1,Etc2,Etc3) values %s"
		jjSmsIns    = "insert into MTMSG_DATA(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		jjMmsIns    = "insert into MTMSG_DATA(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,FILE_NAME1,FILE_NAME2,FILE_NAME3,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		jjlSmsIns   = "insert into MTMSG_DATA_LOW(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		jjlMmsIns   = "insert into MTMSG_DATA_LOW(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,FILE_NAME1,FILE_NAME2,FILE_NAME3,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		hmSmsIns    = "insert into mtmsg_data_hm(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		hmMmsIns    = "insert into mtmsg_data_hm(CALL_FROM,CALL_TO,MSG_TYPE,SUBJECT,MESSAGE,FILE_NAME1,FILE_NAME2,FILE_NAME3,IDENTIFIER,DHN_ETC1,DHN_ETC2,DHN_ETC3) values %s"
		rcsIns      = "insert into RCS_MESSAGE(msg_id, user_contact, schedule_type, msg_group_id, msg_service_type, chatbot_id,agency_id, messagebase_id, service_type, expiry_option ,header  ,footer  ,copy_allowed ,body, buttons, brand_key, platform, brand_id) values %s"
	)

	var (
		msginsStrs, amtsStrs, ftlistsStrs               []string
		ossmsStrs, osmmsStrs, lgusmsStrs, lgummsStrs    []string
		nnsmsStrs, nnmmsStrs, nnlpsmsStrs, nnlpmmsStrs  []string
		tntsmsStrs, tntmmsStrs, jjsmsStrs, jjmmsStrs    []string
		jjlsmsStrs, jjlmmsStrs, hmsmsStrs, hmmmsStrs    []string
		rcsStrs                                         []string

		msginsValues, amtsValues, ftlistsValues               []interface{}
		ossmsValues, osmmsValues, lgusmsValues, lgummsValues  []interface{}
		nnsmsValues, nnmmsValues, nnlpsmsValues, nnlpmmsValues []interface{}
		tntsmsValues, tntmmsValues, jjsmsValues, jjmmsValues  []interface{}
		jjlsmsValues, jjlmmsValues, hmsmsValues, hmmmsValues  []interface{}
		rcsValues                                             []interface{}

		atinsids []interface{}
		upmsgids []interface{}
	)

	var (
		atcnt, ftcnt, ftncnt, fticnt, bcCnt, ftilcnt, ftcscnt int
		lms_smtcnt, lms_grscnt, lms_nascnt, lms_tntcnt        int
		err_atcnt, err_ftcnt, err_fticnt, err_ftilcnt         int
		err_ftcscnt, err_smtcnt, err_grscnt, err_nascnt       int
		err_tntcnt, err_rcscnt, mst_waitcnt                   int
	)

	var (
		msgid, ad_flag, button1, button2, button3, button4, button5, code, image_link, image_url, kind, message, message_type sql.NullString
		msg, msg_sms, only_sms, p_com, p_invoice, phn, profile, reg_dt, remark1, remark2, remark3, remark4, remark5, res_dt, reserve_dt sql.NullString
		result, s_code, sms_kind, sms_lms_tit, sms_sender, syncCol, tmpl_id, wide, supplement, price, currency_type, mem_userid, mem_id sql.NullString
		mem_level, mem_phn_agent, mem_sms_agent, mem_2nd_send, mms_id, mst_type2, mst_type3, mst_2nd_alim, msgcnt, vancnt, mst_sent_voucher sql.NullString
		mem_rcs_send, mem_rcs_send2, mem_rcs_send3, mem_rcs_send4 sql.NullString
		mem_lp_flag, mms_file1, mms_file2, mms_file3 sql.NullString
	)

	var rcsCache rcsMeta
	sendkey := target.resSendKey
	cnt := 0
	startTime := time.Now().Format("15:04:05")

	for rows.Next() {
		if scanErr := rows.Scan(
			&msgid, &ad_flag, &button1, &button2, &button3, &button4, &button5,
			&code, &image_link, &image_url, &kind, &message, &message_type,
			&msg, &msg_sms, &only_sms, &p_com, &p_invoice, &phn, &profile,
			&reg_dt, &remark1, &remark2, &remark3, &remark4, &remark5,
			&res_dt, &reserve_dt, &result, &s_code, &sms_kind, &sms_lms_tit,
			&sms_sender, &syncCol, &tmpl_id, &wide, &supplement, &price, &currency_type,
			&mem_userid, &mem_id, &mem_level, &mem_phn_agent, &mem_sms_agent,
			&mem_2nd_send, &mem_lp_flag, &mms_id, &mst_type2, &mst_type3, &mst_2nd_alim,
			&msgcnt, &mms_file1, &mms_file2, &mms_file3, &vancnt, &mst_sent_voucher,
			&mem_rcs_send, &mem_rcs_send2, &mem_rcs_send3, &mem_rcs_send4,
		); scanErr != nil {
			errlog.Println("tblresultproc - rows.Scan 오류 :", scanErr)
			continue
		}

		cnt++
		isPass := false
		isPayment := true

		var kko_kind, memo string
		var amount, payback, admin_amt float64

		cb_msg_code := code.String
		cb_msg_message_type := message_type.String
		cb_msg_message := message.String

		if msgcnt.String == "0" {
			msgtype := ""
			mem_resend := ""

			if s.EqualFold(mst_type2.String, "AI") || s.EqualFold(mst_type2.String, "AT") {
				if s.Contains(mst_type3.String, "s") {
					msgtype = "SMS"
				} else {
					msgtype = "LMS"
				}
				if s.Contains(mst_type3.String, "wa") && mem_lp_flag.String == "0" {
					mem_resend = "GREEN_SHOT"
				} else if s.Contains(mst_type3.String, "wa") && mem_lp_flag.String == "1" {
					mem_resend = "GREEN_SHOT_G"
				}
				if s.Contains(mst_type3.String, "wb") {
					mem_resend = "LGU"
				}
				if s.Contains(mst_type3.String, "wc") {
					mem_resend = "SMART"
				}
				if s.Contains(mst_type3.String, "wd") {
					mem_resend = "SMTNT"
				}
				if (s.Contains(mst_type3.String, "we") && mem_lp_flag.String == "0") ||
					(s.Contains(mst_type3.String, "wes") && mem_lp_flag.String == "1") ||
					(s.Contains(mst_type3.String, "wem") && mem_lp_flag.String == "1") {
					mem_resend = "JJ"
				} else if mst_type3.String == "we" && mem_lp_flag.String == "1" {
					mem_resend = "JJ_LOW"
				}
				if s.Contains(mst_type3.String, "wf") {
					mem_resend = "HM"
				}
				if s.Contains(mst_type3.String, "rc") {
					mem_resend = "RCS"
					if s.EqualFold(msgtype, "LMS") {
						mem_resend = "SMART"
					}
				}
			} else {
				if s.Contains(mst_type2.String, "s") {
					msgtype = "SMS"
				} else {
					msgtype = "LMS"
				}
				if s.Contains(mst_type2.String, "wa") && mem_lp_flag.String == "0" {
					mem_resend = "GREEN_SHOT"
				} else if s.Contains(mst_type2.String, "wa") && mem_lp_flag.String == "1" {
					mem_resend = "GREEN_SHOT_G"
				}
				if s.Contains(mst_type2.String, "wb") {
					mem_resend = "LGU"
				}
				if s.Contains(mst_type2.String, "wc") {
					mem_resend = "SMART"
				}
				if s.Contains(mst_type2.String, "wd") {
					mem_resend = "SMTNT"
				}
				if (s.Contains(mst_type2.String, "we") && mem_lp_flag.String == "0") ||
					(s.Contains(mst_type2.String, "wes") && mem_lp_flag.String == "1") ||
					(s.Contains(mst_type2.String, "wem") && mem_lp_flag.String == "1") {
					mem_resend = "JJ"
				} else if mst_type2.String == "we" && mem_lp_flag.String == "1" {
					mem_resend = "JJ_LOW"
				}
				if s.Contains(mst_type2.String, "wf") {
					mem_resend = "HM"
				}
				if s.Contains(mst_type2.String, "rc") {
					mem_resend = "RCS"
					if s.EqualFold(mst_type2.String, "rcm") {
						msgtype = "MMS"
					} else if s.EqualFold(mst_type2.String, "rct") {
						msgtype = "TEM"
					}
				}
			}

			phnstr := phn.String
			upperMsgType := s.ToUpper(message_type.String)

			if p_invoice.Valid && len(p_invoice.String) > 0 && s.EqualFold(message_type.String, "ph") {
				if len(mem_resend) <= 0 {
					mem_resend = p_invoice.String
				}
				switch mem_resend {
				case "SMART":
					cb_msg_message_type = "sm"
				case "LGU":
					cb_msg_message_type = "lg"
				case "GREEN_SHOT":
					cb_msg_message_type = "gs"
				case "GREEN_SHOT_G":
					cb_msg_message_type = "nl"
				case "SMTNT":
					cb_msg_message_type = "tn"
				case "JJ":
					cb_msg_message_type = "jj"
				case "JJ_LOW":
					cb_msg_message_type = "jl"
				case "HM":
					cb_msg_message_type = "hm"
				case "RCS":
					cb_msg_message_type = "rc"
				}
			} else {
				cb_msg_message_type = message_type.String
			}

			// 1차 친구톡/브랜드메시지 -> 2차 알림톡 조건
			if (s.HasPrefix(upperMsgType, "F") || s.HasPrefix(upperMsgType, "B") || s.HasPrefix(upperMsgType, "C")) &&
				len(mst_2nd_alim.String) > 0 && mst_2nd_alim.String != "0" {
				if s.EqualFold(result.String, "N") {
					isPass = true
					atinsids = append(atinsids, msgid.String+"AT")
				}
				if len(atinsids) >= at2ndBatch {
					execInClause(db, "update "+conf.REQTABLE2+" set remark3 = 'Y' where MSGID in (%s)", atinsids, "2ND 테이블에서 복사", errlog)
					atinsids = atinsids[:0]
				}
			}

			result_flag := result.String

			if !isPass {
				if s.EqualFold(result.String, "Y") {
					if s.HasPrefix(upperMsgType, "F") {
						if s.EqualFold(message_type.String, "FC") {
							ftcscnt++
							kko_kind = "F"
							admin_amt = cprice.B_price_ft_cs.Float64
							amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "친구톡(CAROUSEL)", cprice.V_price_ft_cs.Float64, cprice.C_price_ft_cs.Float64, cprice.P_price_ft_cs.Float64)
						} else if s.EqualFold(message_type.String, "FL") {
							ftilcnt++
							kko_kind = "I"
							admin_amt = cprice.B_price_ft_il.Float64
							amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "친구톡(이미지리스트)", cprice.V_price_ft_il.Float64, cprice.C_price_ft_il.Float64, cprice.P_price_ft_il.Float64)
						} else if len(image_url.String) <= 1 {
							ftcnt++
							kko_kind = "F"
							admin_amt = cprice.B_price_ft.Float64
							amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "친구톡(텍스트)", cprice.V_price_ft.Float64, cprice.C_price_ft.Float64, cprice.P_price_ft.Float64)
						} else {
							fticnt++
							kko_kind = "I"
							if s.EqualFold(wide.String, "Y") {
								admin_amt = cprice.B_price_ft_w_img.Float64
								amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "친구톡(와이드이미지)", cprice.V_price_ft_w_img.Float64, cprice.C_price_ft_w_img.Float64, cprice.P_price_ft_w_img.Float64)
							} else {
								admin_amt = cprice.B_price_ft_img.Float64
								amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "친구톡(이미지)", cprice.V_price_ft_img.Float64, cprice.C_price_ft_img.Float64, cprice.P_price_ft_img.Float64)
							}
						}

						ftlistsStrs = append(ftlistsStrs, "(?, ?, now())")
						ftlistsValues = append(ftlistsValues, mem_id.String, phnstr)

					} else if s.EqualFold(message_type.String, "at") || s.EqualFold(message_type.String, "al") {
						atcnt++
						kko_kind = "A"
						admin_amt = cprice.B_price_at.Float64
						amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "알림톡(텍스트)", cprice.V_price_at.Float64, cprice.C_price_at.Float64, cprice.P_price_at.Float64)
					} else if s.EqualFold(message_type.String, "ai") {
						atcnt++
						kko_kind = "E"
						admin_amt = cprice.B_price_at.Float64
						amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "알림톡(이미지)", cprice.V_price_at.Float64, cprice.C_price_at.Float64, cprice.P_price_at.Float64)
					} else if s.HasPrefix(upperMsgType, "B") {
						ftcnt++
						kko_kind = "B"
						tV, tP, tB, tC, fV, fP, fB, fC, isN := getBmTargetingPrices(cprice, kind.String)
						if isN {
							ftncnt++
						}
						baseV, baseP, baseB, baseC := getBmBasePrices(cprice, upperMsgType)
						memo = "브랜드자유형(" + BMMESSAGETYPE[upperMsgType] + ")"
						admin_amt = baseB + tB + fB
						if s.EqualFold(mst_sent_voucher.String, "V") {
							amount = baseV + tV + fV
							payback = (baseV - baseP) + (tV - tP) + (fV - fP)
							memo += ",바우처"
						} else {
							amount = baseC + tC + fC
							payback = (baseC - baseP) + (tC - tP) + (fC - fP)
							if s.EqualFold(mst_sent_voucher.String, "B") {
								memo += ",보너스"
							}
						}
					} else if s.HasPrefix(upperMsgType, "C") {
						ftcnt++
						kko_kind = "C"
						tV, tP, tB, tC, fV, fP, fB, fC, isN := getBmTargetingPrices(cprice, kind.String)
						if isN {
							ftncnt++
						}
						baseV, baseP, baseB, baseC := getBmBasePrices(cprice, upperMsgType)
						memo = "브랜드기본형(" + BMMESSAGETYPE[upperMsgType] + ")"
						admin_amt = baseB + tB + fB
						if s.EqualFold(mst_sent_voucher.String, "V") {
							amount = baseV + tV + fV
							payback = (baseV - baseP) + (tV - tP) + (fV - fP)
							memo += ",바우처"
						} else {
							amount = baseC + tC + fC
							payback = (baseC - baseP) + (tC - tP) + (fC - fP)
							if s.EqualFold(mst_sent_voucher.String, "B") {
								memo += ",보너스"
							}
						}
					} else if s.HasPrefix(upperMsgType, "D") {
						tV, tP, tB, tC, fV, fP, fB, fC, _ := getBmTargetingPrices(cprice, kind.String)
						expectedCnt, err := strconv.ParseFloat(remark3.String, 64)
						if err != nil {
							expectedCnt = 0
						}
						sendCnt, _ := strconv.ParseFloat(price.String, 64)

						memo = "브랜드동보(" + BMMESSAGETYPE[upperMsgType] + " | 예상/실발송건수 : " + remark3.String + "/" + price.String + ")"

						var subCnt float64
						if code.String == "0001" {
							err_ftcnt++
							kko_kind = "3"
							subCnt = expectedCnt
						} else if code.String == "0000" {
							bcCnt, _ = strconv.Atoi(price.String)
							ftcnt++
							if sendCnt > expectedCnt {
								kko_kind = "D"
								subCnt = sendCnt - expectedCnt
							} else if sendCnt < expectedCnt {
								kko_kind = "3"
								subCnt = expectedCnt - sendCnt
							} else {
								isPayment = false
							}
						} else {
							err_ftcnt++
							isPayment = false
						}

						if subCnt > 0 {
							baseV, baseP, baseB, baseC := getBmBasePrices(cprice, upperMsgType)
							admin_amt = (baseB + tB + fB) * subCnt
							if s.EqualFold(mst_sent_voucher.String, "V") {
								amount = (baseV + tV + fV) * subCnt
								payback = ((baseV - baseP) + (tV - tP) + (fV - fP)) * subCnt
								memo += ",바우처"
							} else {
								amount = (baseC + tC + fC) * subCnt
								payback = ((baseC - baseP) + (tC - tP) + (fC - fP)) * subCnt
								if s.EqualFold(mst_sent_voucher.String, "B") {
									memo += ",보너스"
								}
							}
						}
					}
				} else {
					// 카카오 실패 시 또는 문자 전용 처리
					if !s.EqualFold(message.String, "InvalidPhoneNumber") && len(mem_resend) > 0 && !s.EqualFold(mem_resend, "NONE") && len(sms_sender.String) > 0 {
						if s.HasPrefix(phnstr, "82") {
							phnstr = "0" + phnstr[2:]
						}

						if vancnt.String != "0" {
							cb_msg_message = "수신거부"
							isPayment = false

							switch mem_resend {
							case "SMART":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_smtcnt++
									cb_msg_message_type = "SM"
									cb_msg_code = "SMT"
								}
							case "LGU":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_nascnt++
									cb_msg_message_type = "LG"
									cb_msg_code = "LGU"
								}
							case "GREEN_SHOT":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_grscnt++
									cb_msg_message_type = "GS"
									cb_msg_code = "GRS"
								}
							case "GREEN_SHOT_G":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_grscnt++
									cb_msg_message_type = "NL"
									cb_msg_code = "GRS"
								}
							case "SMTNT":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_tntcnt++
									cb_msg_message_type = "TN"
									cb_msg_code = "TNT"
								}
							case "JJ":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_smtcnt++
									cb_msg_message_type = "JJ"
									cb_msg_code = "JJ"
								}
							case "JJ_LOW":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_smtcnt++
									cb_msg_message_type = "JL"
									cb_msg_code = "JJ"
								}
							case "HM":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") {
									err_smtcnt++
									cb_msg_message_type = "HM"
									cb_msg_code = "HM"
								}
							case "RCS":
								if s.EqualFold(msgtype, "SMS") || s.EqualFold(msgtype, "LMS") || s.EqualFold(msgtype, "MMS") || s.EqualFold(msgtype, "TEM") {
									err_rcscnt++
									cb_msg_message_type = "RC"
									cb_msg_code = "RCS"
								}
							}
						} else {
							// 2차 발신 처리
							mst_waitcnt++
							cb_msg_message = "결과 수신대기"
							nowStr := time.Now().Format("2006-01-02 15:04:05")

							switch mem_resend {
							case "RCS":
								cb_msg_message_type = "rc"
								cb_msg_code = "RCS"

								// sendkey당 1회만 RCS 메타 조회 (N+1 제거)
								if !rcsCache.loaded && conf.RCS {
									rcsCache = loadRcsMeta(db, target.resSendKey, errlog)
								}

								kko_kind = "R"
								switch rcsCache.kind {
								case "RCSSMS":
									admin_amt = cprice.B_price_rcs_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "RCS SMS", cprice.V_price_rcs_sms.Float64, cprice.C_price_rcs_sms.Float64, cprice.P_price_rcs_sms.Float64)
								case "RCSLMS":
									admin_amt = cprice.B_price_rcs.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "RCS LMS", cprice.V_price_rcs.Float64, cprice.C_price_rcs.Float64, cprice.P_price_rcs.Float64)
								case "RCSMMS":
									admin_amt = cprice.B_price_rcs_mms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "RCS MMS", cprice.V_price_rcs_mms.Float64, cprice.C_price_rcs_mms.Float64, cprice.P_price_rcs_mms.Float64)
								case "RCSTMPL":
									admin_amt = cprice.B_price_rcs_tem.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "RCS TMPL", cprice.V_price_rcs_tem.Float64, cprice.C_price_rcs_tem.Float64, cprice.P_price_rcs_tem.Float64)
								}

								rcsStrs = append(rcsStrs, "(?,?,'0',?,'rcs',?,?,?,?,1,'0',null,1,?,?,?,?,?)")
								rcsValues = append(rcsValues,
									msgid.String, phnstr, remark4.String,
									s.ReplaceAll(sms_sender.String, "-", ""),
									"dhn2021g", rcsCache.template, rcsCache.kind,
									rcsCache.body, rcsCache.btns, rcsCache.brandKey, rcsCache.platform, rcsCache.brandID,
								)

							case "SMART":
								cb_msg_message_type = "sm"
								cb_msg_code = "SMT"
								kko_kind = "P"
								if s.EqualFold(msgtype, "SMS") {
									var rdt interface{} = reserve_dt
									if s.EqualFold(reserve_dt.String, "00000000000000") {
										rdt = sql.NullString{}
									}
									ossmsStrs = append(ossmsStrs, "(?,?,?,?,?,null,?,?,?,?)")
									ossmsValues = append(ossmsValues, sms_sender, phnstr, msg_sms, "", rdt, "0", remark4, msgid, conf.KISACODE)
									admin_amt = cprice.B_price_smt_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(C) SMS", cprice.V_price_smt_sms.Float64, cprice.C_price_smt_sms.Float64, cprice.P_price_smt_sms.Float64)
								} else if s.EqualFold(msgtype, "LMS") {
									var rdt interface{} = reserve_dt
									if reserve_dt.String == "00000000000000" {
										rdt = sql.NullString{}
									}
									osmmsStrs = append(osmmsStrs, "(?,?,?,?,?,?,null,?,?,?,?,?,?,?)")
									osmmsValues = append(osmmsValues, remark4, sms_sender, phnstr, sms_lms_tit, msg_sms, rdt, "0", mms_file1, mms_file2, mms_file3, remark4, msgid, conf.KISACODE)
									if len(mms_file1.String) <= 0 {
										admin_amt = cprice.B_price_smt.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(C) LMS", cprice.V_price_smt.Float64, cprice.C_price_smt.Float64, cprice.P_price_smt.Float64)
									} else {
										admin_amt = cprice.B_price_smt_mms.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(C) MMS", cprice.V_price_smt_mms.Float64, cprice.C_price_smt_mms.Float64, cprice.P_price_smt_mms.Float64)
									}
								}

							case "LGU":
								cb_msg_message_type = "lg"
								cb_msg_code = "LGU"
								kko_kind = "P"
								if s.EqualFold(msgtype, "SMS") {
									lgusmsStrs = append(lgusmsStrs, "(?,?,?,?,?,?,?,?)")
									lgusmsValues = append(lgusmsValues, nowStr, phnstr, sms_sender, msg_sms, msgid, mem_userid, remark4, conf.KISACODE)
									admin_amt = cprice.B_price_nas_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(B) SMS", cprice.V_price_nas_sms.Float64, cprice.C_price_nas_sms.Float64, cprice.P_price_nas_sms.Float64)
								} else if s.EqualFold(msgtype, "LMS") {
									fileCnt := countNonEmpty(mms_file1.String, mms_file2.String, mms_file3.String)
									lgummsStrs = append(lgummsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?,?)")
									lgummsValues = append(lgummsValues, sms_lms_tit, phnstr, sms_sender, nowStr, msg_sms, fileCnt, mms_file1, mms_file2, mms_file3, msgid, mem_userid, remark4, conf.KISACODE)
									if len(mms_file1.String) <= 0 {
										admin_amt = cprice.B_price_nas.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(B) LMS", cprice.V_price_nas.Float64, cprice.C_price_nas.Float64, cprice.P_price_nas.Float64)
									} else {
										admin_amt = cprice.B_price_nas_mms.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(B) MMS", cprice.V_price_nas_mms.Float64, cprice.C_price_nas_mms.Float64, cprice.P_price_nas_mms.Float64)
									}
								}

							case "GREEN_SHOT", "GREEN_SHOT_G":
								if mem_resend == "GREEN_SHOT" {
									cb_msg_message_type = "gs"
								} else {
									cb_msg_message_type = "nl"
								}
								cb_msg_code = "GRS"
								kko_kind = "P"
								useLow := mem_resend == "GREEN_SHOT_G" && !s.HasPrefix(sms_sender.String, "010")

								if s.EqualFold(msgtype, "SMS") {
									if useLow {
										nnlpsmsStrs = append(nnlpsmsStrs, "(?,?,?,?,?,?,?,?,?,'Y')")
										nnlpsmsValues = append(nnlpsmsValues, sms_sender, phnstr, msg_sms, nowStr, "0", "0", msgid, remark4, conf.KISACODE)
									} else {
										nnsmsStrs = append(nnsmsStrs, "(?,?,?,?,?,?,?,?,?,'Y')")
										nnsmsValues = append(nnsmsValues, sms_sender, phnstr, msg_sms, nowStr, "0", "0", msgid, remark4, conf.KISACODE)
									}
									admin_amt = cprice.B_price_grs_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(A) SMS", cprice.V_price_grs_sms.Float64, cprice.C_price_grs_sms.Float64, cprice.P_price_grs_sms.Float64)
								} else if s.EqualFold(msgtype, "LMS") {
									fileCnt := countNonEmpty(mms_file1.String, mms_file2.String, mms_file3.String)
									if useLow {
										nnlpmmsStrs = append(nnlpmmsStrs, "( ?,?,?,?,?,?,?,?,?,?,?,?,?,'Y')")
										nnlpmmsValues = append(nnlpmmsValues, sms_sender, phnstr, sms_lms_tit, msg_sms, nowStr, "0", fileCnt, mms_file1, mms_file2, mms_file3, msgid, remark4, conf.KISACODE)
									} else {
										nnmmsStrs = append(nnmmsStrs, "( ?,?,?,?,?,?,?,?,?,?,?,?,?,'Y')")
										nnmmsValues = append(nnmmsValues, sms_sender, phnstr, sms_lms_tit, msg_sms, nowStr, "0", fileCnt, mms_file1, mms_file2, mms_file3, msgid, remark4, conf.KISACODE)
									}
									if len(mms_file1.String) <= 0 {
										admin_amt = cprice.B_price_grs.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(A) LMS", cprice.V_price_grs.Float64, cprice.C_price_grs.Float64, cprice.P_price_grs.Float64)
									} else {
										admin_amt = cprice.B_price_grs_mms.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(A) MMS", cprice.V_price_grs_mms.Float64, cprice.C_price_grs_mms.Float64, cprice.P_price_grs_mms.Float64)
									}
								}

							case "SMTNT":
								cb_msg_message_type = "tn"
								cb_msg_code = "TNT"
								kko_kind = "P"
								if s.EqualFold(msgtype, "SMS") {
									tntsmsStrs = append(tntsmsStrs, "(?,?,?,?,?,?,?,?,?,?)")
									tntsmsValues = append(tntsmsValues, phnstr, sms_sender, "4", nowStr, nowStr, msg_sms, conf.KISACODE, msgid, mem_userid, remark4)
									admin_amt = cprice.B_price_tnt_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(D) SMS", cprice.V_price_tnt_sms.Float64, cprice.C_price_tnt_sms.Float64, cprice.P_price_tnt_sms.Float64)
								} else if s.EqualFold(msgtype, "LMS") {
									fileCnt := 0
									ft1, ft2, ft3 := "", "", ""
									if len(mms_file1.String) > 0 {
										fileCnt++
										ft1 = "IMG"
									}
									if len(mms_file2.String) > 0 {
										fileCnt++
										ft2 = "IMG"
									}
									if len(mms_file3.String) > 0 {
										fileCnt++
										ft3 = "IMG"
									}
									tntmmsStrs = append(tntmmsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
									tntmmsValues = append(tntmmsValues, phnstr, sms_sender, "6", nowStr, nowStr, sms_lms_tit, msg_sms, fileCnt, ft1, ft2, ft3, mms_file1, mms_file2, mms_file3, conf.KISACODE, msgid, mem_userid, remark4)
									if len(mms_file1.String) <= 0 {
										admin_amt = cprice.B_price_tnt.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(D) LMS", cprice.V_price_tnt.Float64, cprice.C_price_tnt.Float64, cprice.P_price_tnt.Float64)
									} else {
										admin_amt = cprice.B_price_tnt_mms.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, "웹(D) MMS", cprice.V_price_tnt_mms.Float64, cprice.C_price_tnt_mms.Float64, cprice.P_price_tnt_mms.Float64)
									}
								}

							case "JJ", "JJ_LOW", "HM":
								label := "웹(E)"
								switch mem_resend {
								case "JJ":
									cb_msg_message_type = "jj"
									cb_msg_code = "JJ"
								case "JJ_LOW":
									cb_msg_message_type = "jl"
									cb_msg_code = "JJ"
								case "HM":
									cb_msg_message_type = "hm"
									cb_msg_code = "hm"
									label = "웹(F)"
								}
								kko_kind = "P"

								if s.EqualFold(msgtype, "SMS") {
									switch mem_resend {
									case "JJ":
										jjsmsStrs = append(jjsmsStrs, "(?,?,?,?,?,?,?,?,?)")
										jjsmsValues = append(jjsmsValues, sms_sender, phnstr, "SMS", sms_lms_tit, msg_sms, conf.KISACODE, msgid, mem_userid, remark4)
									case "JJ_LOW":
										jjlsmsStrs = append(jjlsmsStrs, "(?,?,?,?,?,?,?,?,?)")
										jjlsmsValues = append(jjlsmsValues, sms_sender, phnstr, "SMS", sms_lms_tit, msg_sms, conf.KISACODE, msgid, mem_userid, remark4)
									case "HM":
										hmsmsStrs = append(hmsmsStrs, "(?,?,?,?,?,?,?,?,?)")
										hmsmsValues = append(hmsmsValues, sms_sender, phnstr, "SMS", sms_lms_tit, msg_sms, conf.KISACODE, msgid, mem_userid, remark4)
									}
									admin_amt = cprice.B_price_smt_sms.Float64
									amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, label+" SMS", cprice.V_price_smt_sms.Float64, cprice.C_price_smt_sms.Float64, cprice.P_price_smt_sms.Float64)
								} else if s.EqualFold(msgtype, "LMS") {
									mtType := "LMS"
									if (mms_file1.Valid && mms_file1.String != "") || (mms_file2.Valid && mms_file2.String != "") || (mms_file3.Valid && mms_file3.String != "") {
										mtType = "MMS"
									}
									f1, f2, f3 := nullableFileVal(mms_file1), nullableFileVal(mms_file2), nullableFileVal(mms_file3)
									switch mem_resend {
									case "JJ":
										jjmmsStrs = append(jjmmsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?)")
										jjmmsValues = append(jjmmsValues, sms_sender, phnstr, mtType, sms_lms_tit, msg_sms, f1, f2, f3, conf.KISACODE, msgid, mem_userid, remark4)
									case "JJ_LOW":
										jjlmmsStrs = append(jjlmmsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?)")
										jjlmmsValues = append(jjlmmsValues, sms_sender, phnstr, mtType, sms_lms_tit, msg_sms, f1, f2, f3, conf.KISACODE, msgid, mem_userid, remark4)
									case "HM":
										hmmmsStrs = append(hmmmsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?)")
										hmmmsValues = append(hmmmsValues, sms_sender, phnstr, mtType, sms_lms_tit, msg_sms, f1, f2, f3, conf.KISACODE, msgid, mem_userid, remark4)
									}
									if len(mms_file1.String) <= 0 {
										admin_amt = cprice.B_price_smt.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, label+" LMS", cprice.V_price_smt.Float64, cprice.C_price_smt.Float64, cprice.P_price_smt.Float64)
									} else {
										admin_amt = cprice.B_price_smt_mms.Float64
										amount, payback, memo = calcVoucherPrice(mst_sent_voucher.String, label+" MMS", cprice.V_price_smt_mms.Float64, cprice.C_price_smt_mms.Float64, cprice.P_price_smt_mms.Float64)
									}
								}
							}
						}
					} else {
						// 2차 발신 없는 카카오 실패 처리
						isPayment = false
						if s.HasPrefix(upperMsgType, "F") {
							if s.EqualFold(message_type.String, "FC") {
								err_ftcscnt++
							} else if s.EqualFold(message_type.String, "FL") {
								err_ftilcnt++
							} else if len(image_url.String) <= 0 {
								err_ftcnt++
							} else {
								err_fticnt++
							}
						} else if s.EqualFold(message_type.String, "at") || s.EqualFold(message_type.String, "al") || s.EqualFold(message_type.String, "ai") {
							err_atcnt++
						} else if s.HasPrefix(upperMsgType, "B") || s.HasPrefix(upperMsgType, "C") || s.HasPrefix(upperMsgType, "E") {
							err_ftcnt++
						}
					}
				}

				var remark3Val interface{} = remark3
				if s.HasPrefix(s.ToUpper(cb_msg_message_type), "D") && kind.String == "F" {
					remark3Val = remark3.String + "/" + price.String
				}

				tmplId := ""
				if len(tmpl_id.String) > 30 {
					tmplId = tmpl_id.String[:30]
				}

				msginsStrs = append(msginsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
				msginsValues = append(msginsValues,
					msgid, ad_flag, button1, button2, button3, button4, button5,
					cb_msg_code, image_link, image_url, kind, cb_msg_message, cb_msg_message_type,
					"", "", only_sms, p_com, p_invoice, phn, profile,
					reg_dt, remark1, remark2, remark3Val, remark4, remark5,
					res_dt, reserve_dt, result_flag, s_code, sms_kind, sms_lms_tit,
					sms_sender, syncCol, tmplId, mem_userid, wide,
				)

				if vancnt.String == "0" && isPayment {
					if amount <= 0 {
						amount = admin_amt
					}
					amtsStrs = append(amtsStrs, "(now(),?,?,?,?,?,?)")
					amtsValues = append(amtsValues, kko_kind, amount, memo, msgid.String, payback, admin_amt)
				}
			}
		}

		upmsgids = append(upmsgids, msgid.String)
		if remark4.Valid && remark4.String != "" {
			sendkey = remark4.String
		}

		// 1000건 단위 중간 플러시
		if len(msginsStrs) >= tblBatchSize {
			msginsStrs, msginsValues = flushInsert(db, insstr, msginsStrs, msginsValues, "MSG", errlog)
		}
		if len(ftlistsStrs) >= tblBatchSize {
			ftlistsStrs, ftlistsValues = flushInsert(db, ftListIns, ftlistsStrs, ftlistsValues, "FT List", errlog)
		}
		if len(upmsgids) >= tblBatchSize {
			execInClause(db, "delete from "+conf.RESULTTABLE+" where MSGID in (%s)", upmsgids, "Result Table Delete", errlog)
			upmsgids = upmsgids[:0]
		}
		if len(amtsStrs) >= tblBatchSize {
			amtsStrs, amtsValues = flushInsert(db, amtinsstr, amtsStrs, amtsValues, "AMT", errlog)
		}
		if len(ossmsStrs) >= tblBatchSize {
			ossmsStrs, ossmsValues = flushInsert(db, osSmsIns, ossmsStrs, ossmsValues, "스마트미 SMS", errlog)
		}
		if len(osmmsStrs) >= tblBatchSize {
			osmmsStrs, osmmsValues = flushInsert(db, osMmsIns, osmmsStrs, osmmsValues, "스마트미 LMS", errlog)
		}
		if len(lgusmsStrs) >= tblBatchSize {
			lgusmsStrs, lgusmsValues = flushInsert(db, lguSmsIns, lgusmsStrs, lgusmsValues, "LGU SMS", errlog)
		}
		if len(lgummsStrs) >= tblBatchSize {
			lgummsStrs, lgummsValues = flushInsert(db, lguMmsIns, lgummsStrs, lgummsValues, "LGU LMS", errlog)
		}
		if len(nnsmsStrs) >= tblBatchSize {
			nnsmsStrs, nnsmsValues = flushInsert(db, nnSmsIns, nnsmsStrs, nnsmsValues, "나노 SMS", errlog)
		}
		if len(nnmmsStrs) >= tblBatchSize {
			nnmmsStrs, nnmmsValues = flushInsert(db, nnMmsIns, nnmmsStrs, nnmmsValues, "나노 LMS", errlog)
		}
		if len(nnlpsmsStrs) >= tblBatchSize {
			nnlpsmsStrs, nnlpsmsValues = flushInsert(db, nnLpSmsIns, nnlpsmsStrs, nnlpsmsValues, "나노 저가망 SMS", errlog)
		}
		if len(nnlpmmsStrs) >= tblBatchSize {
			nnlpmmsStrs, nnlpmmsValues = flushInsert(db, nnLpMmsIns, nnlpmmsStrs, nnlpmmsValues, "나노 저가망 LMS", errlog)
		}
		if len(tntsmsStrs) >= tblBatchSize {
			tntsmsStrs, tntsmsValues = flushInsert(db, tntSmsIns, tntsmsStrs, tntsmsValues, "SMTNT SMS", errlog)
		}
		if len(tntmmsStrs) >= tblBatchSize {
			tntmmsStrs, tntmmsValues = flushInsert(db, tntMmsIns, tntmmsStrs, tntmmsValues, "SMTNT LMS", errlog)
		}
		if len(jjsmsStrs) >= tblBatchSize {
			jjsmsStrs, jjsmsValues = flushInsert(db, jjSmsIns, jjsmsStrs, jjsmsValues, "JJ SMS", errlog)
		}
		if len(jjmmsStrs) >= tblBatchSize {
			jjmmsStrs, jjmmsValues = flushInsert(db, jjMmsIns, jjmmsStrs, jjmmsValues, "JJ LMS", errlog)
		}
		if len(jjlsmsStrs) >= tblBatchSize {
			jjlsmsStrs, jjlsmsValues = flushInsert(db, jjlSmsIns, jjlsmsStrs, jjlsmsValues, "JJ LOW SMS", errlog)
		}
		if len(jjlmmsStrs) >= tblBatchSize {
			jjlmmsStrs, jjlmmsValues = flushInsert(db, jjlMmsIns, jjlmmsStrs, jjlmmsValues, "JJ LOW LMS", errlog)
		}
		if len(hmsmsStrs) >= tblBatchSize {
			hmsmsStrs, hmsmsValues = flushInsert(db, hmSmsIns, hmsmsStrs, hmsmsValues, "HM SMS", errlog)
		}
		if len(hmmmsStrs) >= tblBatchSize {
			hmmmsStrs, hmmmsValues = flushInsert(db, hmMmsIns, hmmmsStrs, hmmmsValues, "HM LMS", errlog)
		}
		if len(rcsStrs) >= tblBatchSize {
			rcsStrs, rcsValues = flushInsert(db, rcsIns, rcsStrs, rcsValues, "RCS", errlog)
		}
	}

	if rErr := rows.Err(); rErr != nil {
		errlog.Println("tblresultproc - rows.Err (sendkey:", target.resSendKey, ") :", rErr)
	}

	// 잔여 데이터 최종 플러시
	flushInsert(db, insstr, msginsStrs, msginsValues, "MSG", errlog)
	if len(upmsgids) > 0 {
		execInClause(db, "delete from "+conf.RESULTTABLE+" where MSGID in (%s)", upmsgids, "Result Table Delete", errlog)
	}
	flushInsert(db, ftListIns, ftlistsStrs, ftlistsValues, "FT List", errlog)
	if len(atinsids) > 0 {
		execInClause(db, "update "+conf.REQTABLE2+" set remark3 = 'Y' where MSGID in (%s)", atinsids, "2ND 테이블에서 복사", errlog)
	}
	flushInsert(db, amtinsstr, amtsStrs, amtsValues, "AMT", errlog)
	flushInsert(db, osSmsIns, ossmsStrs, ossmsValues, "스마트미 SMS", errlog)
	flushInsert(db, osMmsIns, osmmsStrs, osmmsValues, "스마트미 LMS", errlog)
	flushInsert(db, lguSmsIns, lgusmsStrs, lgusmsValues, "LGU SMS", errlog)
	flushInsert(db, lguMmsIns, lgummsStrs, lgummsValues, "LGU LMS", errlog)
	flushInsert(db, nnSmsIns, nnsmsStrs, nnsmsValues, "나노 SMS", errlog)
	flushInsert(db, nnMmsIns, nnmmsStrs, nnmmsValues, "나노 LMS", errlog)
	flushInsert(db, nnLpSmsIns, nnlpsmsStrs, nnlpsmsValues, "나노 저가망 SMS", errlog)
	flushInsert(db, nnLpMmsIns, nnlpmmsStrs, nnlpmmsValues, "나노 저가망 LMS", errlog)
	flushInsert(db, tntSmsIns, tntsmsStrs, tntsmsValues, "SMTNT SMS", errlog)
	flushInsert(db, tntMmsIns, tntmmsStrs, tntmmsValues, "SMTNT LMS", errlog)
	flushInsert(db, jjSmsIns, jjsmsStrs, jjsmsValues, "JJ SMS", errlog)
	flushInsert(db, jjMmsIns, jjmmsStrs, jjmmsValues, "JJ LMS", errlog)
	flushInsert(db, jjlSmsIns, jjlsmsStrs, jjlsmsValues, "JJ LOW SMS", errlog)
	flushInsert(db, jjlMmsIns, jjlmmsStrs, jjlmmsValues, "JJ LOW LMS", errlog)
	flushInsert(db, hmSmsIns, hmsmsStrs, hmsmsValues, "HM SMS", errlog)
	flushInsert(db, hmMmsIns, hmmmsStrs, hmmmsValues, "HM LMS", errlog)
	flushInsert(db, rcsIns, rcsStrs, rcsValues, "RCS", errlog)

	if len(sendkey) > 0 && cnt > 0 {
		const cntupdate = `
			update cb_wt_msg_sent
			set mst_ft = ifnull(mst_ft,0) + ?,
			    mst_ft_img = ifnull(mst_ft_img,0) + ?,
			    mst_at = ifnull(mst_at,0) + ?,
			    mst_grs = ifnull(mst_grs,0) + ?,
			    mst_nas = ifnull(mst_nas,0) + ?,
			    mst_smt = ifnull(mst_smt,0) + ?,
			    mst_cs = ifnull(mst_cs,0) + ?,
			    mst_il = ifnull(mst_il,0) + ?,
			    mst_err_ft = ifnull(mst_err_ft,0) + ?,
			    mst_err_ft_img = ifnull(mst_err_ft_img,0) + ?,
			    mst_err_at = ifnull(mst_err_at,0) + ?,
			    mst_err_grs = ifnull(mst_err_grs,0) + ?,
			    mst_err_nas = ifnull(mst_err_nas,0) + ?,
			    mst_err_smt = ifnull(mst_err_smt,0) + ?,
			    mst_err_rcs = ifnull(mst_err_rcs,0) + ?,
			    mst_err_cs = ifnull(mst_err_cs,0) + ?,
			    mst_err_il = ifnull(mst_err_il,0) + ?,
			    mst_wait = ifnull(mst_wait,0) + ?,
			    mst_tnt = ifnull(mst_tnt,0) + ?,
			    mst_err_tnt = ifnull(mst_err_tnt,0) + ?,
			    mst_015 = ifnull(mst_015,0) + ?,
			    mst_phn = ifnull(mst_phn,0) + ?
			where mst_id = ?`
		if _, err := db.Exec(cntupdate,
			ftcnt, fticnt, atcnt, lms_grscnt, lms_nascnt, lms_smtcnt, ftcscnt, ftilcnt,
			err_ftcnt, err_fticnt, err_atcnt, err_grscnt, err_nascnt, err_smtcnt, err_rcscnt,
			err_ftcscnt, err_ftilcnt, mst_waitcnt, lms_tntcnt, err_tntcnt, bcCnt, ftncnt, sendkey,
		); err != nil {
			errlog.Println("tblresultproc - cb_wt_msg_sent 카카오 메세지 수량 처리 중 오류 발생 ", err.Error())
		}
	}

	if cnt > 0 {
		stdlog.Printf("tblresultproc - ( %s ) Result 처리 - %s : %d 건 처리 완료", startTime, target.resSendKey, cnt)
	}
}

func flushInsert(db *sql.DB, queryFmt string, strs []string, values []interface{}, label string, errlog interface{ Println(...interface{}) }) ([]string, []interface{}) {
	if len(strs) == 0 {
		return strs, values
	}
	stmt := fmt.Sprintf(queryFmt, s.Join(strs, ","))
	if _, err := db.Exec(stmt, values...); err != nil {
		errlog.Println("tblresultproc -", label, "Table Insert 처리 중 오류 발생 :", err.Error())
	}
	return strs[:0], values[:0]
}

func execInClause(db *sql.DB, queryFmt string, ids []interface{}, label string, errlog interface{ Println(...interface{}) }) {
	if len(ids) == 0 {
		return
	}
	placeholders := s.Repeat("?,", len(ids)-1) + "?"
	stmt := fmt.Sprintf(queryFmt, placeholders)
	if _, err := db.Exec(stmt, ids...); err != nil {
		errlog.Println("tblresultproc -", label, "처리 중 오류 발생 :", err.Error())
	}
}

func loadRcsMeta(db *sql.DB, resSendKey string, errlog interface{ Println(...interface{}) }) rcsMeta {
	meta := rcsMeta{loaded: true}
	const rcsRowSql = `
		SELECT
			a.msr_template, a.msr_kind, a.msr_button, a.msr_body, a.msr_brandkey, a.msr_platform,
			(select b.brd_brand from cb_wt_brand b where a.msr_brandkey = b.brd_brand_key limit 1) brand_id
		FROM cb_wt_msg_rcs a
		WHERE a.msr_mst_id = ?`

	var tmpl, kind, btns, body, brandKey, platform, brandID sql.NullString
	if err := db.QueryRow(rcsRowSql, resSendKey).Scan(&tmpl, &kind, &btns, &body, &brandKey, &platform, &brandID); err != nil {
		errlog.Println("tblresultproc - RCS Table 조회 중 오류 발생 err :", err, "/ msr_mst_id :", resSendKey)
		return meta
	}
	meta.template = tmpl.String
	meta.kind = kind.String
	meta.btns = btns.String
	meta.body = body.String
	meta.brandKey = brandKey.String
	meta.platform = platform.String
	meta.brandID = brandID.String
	return meta
}

func calcVoucherPrice(voucher, baseMemo string, vPrice, cPrice, pPrice float64) (amount, payback float64, memo string) {
	if s.EqualFold(voucher, "V") {
		return vPrice, vPrice - pPrice, baseMemo + ",바우처"
	}
	memo = baseMemo
	if s.EqualFold(voucher, "B") {
		memo += ",보너스"
	}
	return cPrice, cPrice - pPrice, memo
}

func countNonEmpty(vals ...string) int {
	n := 0
	for _, v := range vals {
		if len(v) > 0 {
			n++
		}
	}
	return n
}

func nullableFileVal(ns sql.NullString) interface{} {
	if ns.Valid && ns.String != "" {
		return ns.String
	}
	return sql.NullString{}
}

func getBmTargetingPrices(cprice baseprice.BasePrice, kindStr string) (tV, tP, tB, tC, fV, fP, fB, fC float64, isN bool) {
	switch s.ToUpper(kindStr) {
	case "N":
		return cprice.V_price_bm_t_n.Float64, cprice.P_price_bm_t_n.Float64, cprice.B_price_bm_t_n.Float64, cprice.C_price_bm_t_n.Float64,
			cprice.V_price_bm_nf.Float64, cprice.P_price_bm_nf.Float64, cprice.B_price_bm_nf.Float64, cprice.C_price_bm_nf.Float64, true
	case "I", "O":
		return cprice.V_price_bm_t_i.Float64, cprice.P_price_bm_t_i.Float64, cprice.B_price_bm_t_i.Float64, cprice.C_price_bm_t_i.Float64,
			cprice.V_price_bm_f.Float64, cprice.P_price_bm_f.Float64, cprice.B_price_bm_f.Float64, cprice.C_price_bm_f.Float64, false
	case "F":
		return cprice.V_price_bm_t_f.Float64, cprice.P_price_bm_t_f.Float64, cprice.B_price_bm_t_f.Float64, cprice.C_price_bm_t_f.Float64,
			cprice.V_price_bm_f.Float64, cprice.P_price_bm_f.Float64, cprice.B_price_bm_f.Float64, cprice.C_price_bm_f.Float64, false
	default: // "M" 및 기타
		return cprice.V_price_bm_t_m.Float64, cprice.P_price_bm_t_m.Float64, cprice.B_price_bm_t_m.Float64, cprice.C_price_bm_t_m.Float64,
			cprice.V_price_bm_nf.Float64, cprice.P_price_bm_nf.Float64, cprice.B_price_bm_nf.Float64, cprice.C_price_bm_nf.Float64, false
	}
}

func getBmBasePrices(cprice baseprice.BasePrice, upperType string) (v, p, b, c float64) {
	switch upperType {
	case "B1":
		return cprice.V_price_bm_b1.Float64, cprice.P_price_bm_b1.Float64, cprice.B_price_bm_b1.Float64, cprice.C_price_bm_b1.Float64
	case "B2":
		return cprice.V_price_bm_b2.Float64, cprice.P_price_bm_b2.Float64, cprice.B_price_bm_b2.Float64, cprice.C_price_bm_b2.Float64
	case "B3":
		return cprice.V_price_bm_b3.Float64, cprice.P_price_bm_b3.Float64, cprice.B_price_bm_b3.Float64, cprice.C_price_bm_b3.Float64
	case "B4":
		return cprice.V_price_bm_b4.Float64, cprice.P_price_bm_b4.Float64, cprice.B_price_bm_b4.Float64, cprice.C_price_bm_b4.Float64
	case "B5":
		return cprice.V_price_bm_b5.Float64, cprice.P_price_bm_b5.Float64, cprice.B_price_bm_b5.Float64, cprice.C_price_bm_b5.Float64
	case "B6":
		return cprice.V_price_bm_b6.Float64, cprice.P_price_bm_b6.Float64, cprice.B_price_bm_b6.Float64, cprice.C_price_bm_b6.Float64
	case "B7":
		return cprice.V_price_bm_b7.Float64, cprice.P_price_bm_b7.Float64, cprice.B_price_bm_b7.Float64, cprice.C_price_bm_b7.Float64
	case "B8":
		return cprice.V_price_bm_b8.Float64, cprice.P_price_bm_b8.Float64, cprice.B_price_bm_b8.Float64, cprice.C_price_bm_b8.Float64
	case "B9":
		return cprice.V_price_bm_b9.Float64, cprice.P_price_bm_b9.Float64, cprice.B_price_bm_b9.Float64, cprice.C_price_bm_b9.Float64
	case "C1":
		return cprice.V_price_bm_c1.Float64, cprice.P_price_bm_c1.Float64, cprice.B_price_bm_c1.Float64, cprice.C_price_bm_c1.Float64
	case "C2":
		return cprice.V_price_bm_c2.Float64, cprice.P_price_bm_c2.Float64, cprice.B_price_bm_c2.Float64, cprice.C_price_bm_c2.Float64
	case "C3":
		return cprice.V_price_bm_c3.Float64, cprice.P_price_bm_c3.Float64, cprice.B_price_bm_c3.Float64, cprice.C_price_bm_c3.Float64
	case "C4":
		return cprice.V_price_bm_c4.Float64, cprice.P_price_bm_c4.Float64, cprice.B_price_bm_c4.Float64, cprice.C_price_bm_c4.Float64
	case "C5":
		return cprice.V_price_bm_c5.Float64, cprice.P_price_bm_c5.Float64, cprice.B_price_bm_c5.Float64, cprice.C_price_bm_c5.Float64
	case "C6":
		return cprice.V_price_bm_c6.Float64, cprice.P_price_bm_c6.Float64, cprice.B_price_bm_c6.Float64, cprice.C_price_bm_c6.Float64
	case "C7":
		return cprice.V_price_bm_c7.Float64, cprice.P_price_bm_c7.Float64, cprice.B_price_bm_c7.Float64, cprice.C_price_bm_c7.Float64
	case "C8":
		return cprice.V_price_bm_c8.Float64, cprice.P_price_bm_c8.Float64, cprice.B_price_bm_c8.Float64, cprice.C_price_bm_c8.Float64
	case "C9":
		return cprice.V_price_bm_c9.Float64, cprice.P_price_bm_c9.Float64, cprice.B_price_bm_c9.Float64, cprice.C_price_bm_c9.Float64
	case "D1":
		return cprice.V_price_bm_d1.Float64, cprice.P_price_bm_d1.Float64, cprice.B_price_bm_d1.Float64, cprice.C_price_bm_d1.Float64
	case "D2":
		return cprice.V_price_bm_d2.Float64, cprice.P_price_bm_d2.Float64, cprice.B_price_bm_d2.Float64, cprice.C_price_bm_d2.Float64
	case "D3":
		return cprice.V_price_bm_d3.Float64, cprice.P_price_bm_d3.Float64, cprice.B_price_bm_d3.Float64, cprice.C_price_bm_d3.Float64
	case "D4":
		return cprice.V_price_bm_d4.Float64, cprice.P_price_bm_d4.Float64, cprice.B_price_bm_d4.Float64, cprice.C_price_bm_d4.Float64
	case "D5":
		return cprice.V_price_bm_d5.Float64, cprice.P_price_bm_d5.Float64, cprice.B_price_bm_d5.Float64, cprice.C_price_bm_d5.Float64
	case "D6":
		return cprice.V_price_bm_d6.Float64, cprice.P_price_bm_d6.Float64, cprice.B_price_bm_d6.Float64, cprice.C_price_bm_d6.Float64
	case "D7":
		return cprice.V_price_bm_d7.Float64, cprice.P_price_bm_d7.Float64, cprice.B_price_bm_d7.Float64, cprice.C_price_bm_d7.Float64
	case "D8":
		return cprice.V_price_bm_d8.Float64, cprice.P_price_bm_d8.Float64, cprice.B_price_bm_d8.Float64, cprice.C_price_bm_d8.Float64
	case "D9":
		return cprice.V_price_bm_d9.Float64, cprice.P_price_bm_d9.Float64, cprice.B_price_bm_d9.Float64, cprice.C_price_bm_d9.Float64
	}
	return 0, 0, 0, 0
}