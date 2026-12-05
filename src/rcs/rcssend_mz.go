package rcs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"webagent/src/config"
	"webagent/src/databasepool"
)

var mzSendSession = &RmgpSession{line: "SEND"}

// 1. 발송 프로세스 스케줄러 진입점
func ProcessMZ(ctx context.Context) {
	config.Stdlog.Println("Rcs MZ(RMGP) - 발송 프로세스 시작")

	// 유휴 시 30초마다 PING 송신하여 SEND 세션 유지
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sendMzPing()
			}
		}
	}()

	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			config.Stdlog.Println("Rcs MZ(RMGP) - process가 5초 후에 종료")
			time.Sleep(5 * time.Second)
			mzSendSession.mu.Lock()
			mzSendSession.closeConn()
			mzSendSession.mu.Unlock()
			config.Stdlog.Println("Rcs MZ(RMGP) - process 종료 완료")
			return
		default:
			wg.Add(1)
			go rcsProcessMZ(&wg)
			wg.Wait()
		}
	}
}

// PING 송신 및 PONG 수신 (연결 유지용)
func sendMzPing() {
	mzSendSession.mu.Lock()
	defer mzSendSession.mu.Unlock()

	if !mzSendSession.isReady || mzSendSession.conn == nil {
		return
	}
	pingPkt := fmt.Sprintf("BEGIN PING\r\nKEY:%d\r\nEND\r\n", time.Now().Unix())
	_ = mzSendSession.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := mzSendSession.conn.Write([]byte(pingPkt)); err != nil {
		mzSendSession.closeConn()
		return
	}
	if _, err := mzSendSession.readFrame(5 * time.Second); err != nil {
		mzSendSession.closeConn()
	}
}

type mzSendItem struct {
	rcsID      string
	msgID      string
	msgGroupID string
	pkt        RmgpRcsPacket
}

func rcsProcessMZ(wg *sync.WaitGroup) {
	defer wg.Done()
	defer func() {
		if r := recover(); r != nil {
			config.Stdlog.Println("Rcs MZ(RMGP) - rcssend panic 발생 원인 : ", r)
			if err, ok := r.(error); ok {
				if strings.Contains(err.Error(), "connection refused") {
					for {
						config.Stdlog.Println("Rcs MZ(RMGP) - rcssend send ping to DB")
						if dbErr := databasepool.DB.Ping(); dbErr == nil {
							break
						}
						time.Sleep(10 * time.Second)
					}
				}
			}
		}
	}()

	var db = databasepool.DB
	var stdlog = config.Stdlog

	// platform = 'MZ' 인 데이터 500건씩 조회
	reqsql := `SELECT rcs_id, msg_id, user_contact, schedule_type, msg_group_id, msg_service_type,
	                  chatbot_id, agency_id, messagebase_id, service_type, expiry_option, header,
	                  footer, copy_allowed, body, buttons, agency_key, brand_key, brand_id
	           FROM RCS_MESSAGE
	           WHERE platform = 'MZ'
	           ORDER BY rcs_id LIMIT 0, 500`

	reqrows, err := db.Query(reqsql)
	if err != nil {
		panic(err)
	}

	resinsStrs := []string{}
	resinsValues := []interface{}{}
	resinsquery := `INSERT IGNORE INTO RCS_MESSAGE_RESULT(
		rcs_id, msg_id, user_contact, schedule_type, msg_group_id, msg_service_type,
		chatbot_id, agency_id, messagebase_id, service_type, expiry_option, header,
		footer, copy_allowed, body, buttons, status, sentTime, timestamp, error, proc, platform, brand_id
	) VALUES %s`

	delrcsids := []interface{}{}
	sendList := []mzSendItem{}

	for reqrows.Next() {
		var rcsID, expiryOpt, header string
		var msgID, userContact, msgGroupID, msgServiceType, chatbotID, agencyID, messageBaseID, serviceType, footer, body, buttons, agencyKey, brandKey, brandId sql.NullString
		var scheduleType int
		var copyAllowed int

		err := reqrows.Scan(
			&rcsID, &msgID, &userContact, &scheduleType, &msgGroupID, &msgServiceType,
			&chatbotID, &agencyID, &messageBaseID, &serviceType, &expiryOpt, &header,
			&footer, &copyAllowed, &body, &buttons, &agencyKey, &brandKey, &brandId,
		)
		if err != nil {
			continue
		}

		// 1. TYPE 매핑
		rmgpType := "RCS"
		svcType := strings.ToUpper(serviceType.String)
		if strings.Contains(svcType, "LMS") {
			rmgpType = "RCL"
		} else if strings.Contains(svcType, "MMS") {
			rmgpType = "RCM"
		}

		// 2. PHONE 숫자만 추출
		cleanPhone := strings.NewReplacer("-", "", " ", "").Replace(userContact.String)

		// 3. EXPIRYOPT 매핑
		expOpt := strings.TrimSpace(expiryOpt)
		if expOpt == "" {
			expOpt = "1"
		}

		// 4. Body (JSON) 파싱 -> 통합 RCS MESSAGE JSON 조립
		var parsedBody map[string]interface{}
		var msgBody RmgpMessageBody
		if body.Valid && body.String != "" {
			_ = json.Unmarshal([]byte(body.String), &parsedBody)
			if v, ok := parsedBody["description"].(string); ok {
				msgBody.Description = v
			}
			if rmgpType != "RCS" {
				if v, ok := parsedBody["title"].(string); ok {
					msgBody.Title = v
				}
			}
			if rmgpType == "RCM" {
				mediaVal := ""
				if v, ok := parsedBody["media"].(string); ok {
					mediaVal = v
				} else if v, ok := parsedBody["mediaUrl"].(string); ok {
					mediaVal = v
				}
				if mediaVal != "" && !strings.HasPrefix(mediaVal, "maapfile://") {
					mediaVal = "maapfile://" + mediaVal
				}
				msgBody.Media = mediaVal
			}
		}

		payload := RmgpMessagePayload{
			Body: msgBody,
		}

		// 5. BUTTON 처리
		rawBtn := strings.TrimSpace(buttons.String)
		if buttons.Valid && len(rawBtn) > 2 && rawBtn != "[]" && rawBtn != "{}" {
			var compactBtn bytes.Buffer
			if err := json.Compact(&compactBtn, []byte(rawBtn)); err == nil {
				payload.Buttons = json.RawMessage(compactBtn.Bytes())
			}
		}

		var jsonBuf bytes.Buffer
		enc := json.NewEncoder(&jsonBuf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(payload)
		msgJsonStr := strings.TrimRight(jsonBuf.String(), "\r\n")

		pkt := RmgpRcsPacket{
			Type:      rmgpType,
			Key:       rcsID,
			Phone:     cleanPhone,
			Callback:  chatbotID.String,
			Header:    "0",
			Message:   msgJsonStr,
			AgencyID:  agencyID.String,
			AgencyKey: agencyKey.String,
			BrID:      brandId.String,
			BrKey:     brandKey.String,
			MsgbID:    messageBaseID.String,
			ExpiryOpt: expOpt,
		}

		// 발송 전 먼저 결과 테이블에 '200', proc='N'으로 넣을 데이터 적재
		resinsStrs = append(resinsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,now(),now(),?,?,?,?)")
		resinsValues = append(resinsValues,
			rcsID, msgID.String, userContact.String, fmt.Sprintf("%d", scheduleType),
			msgGroupID.String, msgServiceType.String, chatbotID.String, agencyID.String,
			messageBaseID.String, serviceType.String, expiryOpt, header,
			footer.String, fmt.Sprintf("%d", copyAllowed), body.String, buttons.String,
			"200", "", "N", "MZ", brandId.String,
		)

		delrcsids = append(delrcsids, rcsID)
		sendList = append(sendList, mzSendItem{
			rcsID:      rcsID,
			msgID:      msgID.String,
			msgGroupID: msgGroupID.String,
			pkt:        pkt,
		})
	}
	reqrows.Close() // 💡 발송 전 DB 커서 즉시 반환

	if len(sendList) == 0 {
		time.Sleep(time.Millisecond * 500)
		return
	}

	// 💡 [핵심] 6. TCP 발송 전에 RCS_MESSAGE_RESULT 선(先) 벌크 인서트 (REPORT 선도착 유실 원천 차단)
	stmt := fmt.Sprintf(resinsquery, strings.Join(resinsStrs, ","))
	if _, err := db.Exec(stmt, resinsValues...); err != nil {
		stdlog.Println("Rcs MZ(RMGP) - Result Table 선 Insert 오류 (발송 중단) : " + err.Error())
		time.Sleep(time.Second * 1)
		return
	}

	// 7. RCS_MESSAGE 원본 큐 삭제
	placeholders := strings.Repeat("?,", len(delrcsids)-1) + "?"
	delQuery := fmt.Sprintf("DELETE FROM RCS_MESSAGE WHERE rcs_id IN (%s)", placeholders)
	if _, err1 := db.Exec(delQuery, delrcsids...); err1 != nil {
		stdlog.Println("Rcs MZ(RMGP) - Delete 오류 발생 :", err1)
	}

	// 8. RMGP TCP 전송 및 ACK 응답 수신 (실패 건만 UPDATE)
	failUpdSql := `UPDATE RCS_MESSAGE_RESULT
	               SET status = 'fail', error = ?, proc = 'P'
	               WHERE rcs_id = ? AND platform = 'MZ' AND IFNULL(proc, '') NOT IN ('P', 'Y')`

	for _, item := range sendList {
		code, dataMsg, sendErr := sendRcsViaRMGP(item.pkt)

		if sendErr != nil {
			errMsg := sendErr.Error()
			stdlog.Printf("Rcs MZ(RMGP) - 전송/수신 에러 [rcs_id=%s, group=%s]: %v", item.rcsID, item.msgGroupID, sendErr)
			if _, uErr := db.Exec(failUpdSql, errMsg, item.rcsID); uErr != nil {
				stdlog.Println("Rcs MZ(RMGP) - 발송실패 Update 에러 :", uErr)
			}
		} else if code != "100" {
			errMsg := fmt.Sprintf("[%s] %s", code, dataMsg)
			stdlog.Printf("Rcs MZ(RMGP) - ACK 거절 [rcs_id=%s, group=%s, code=%s, data=%s, msgid=%s]", item.rcsID, item.msgGroupID, code, dataMsg, item.msgID)
			if _, uErr := db.Exec(failUpdSql, errMsg, item.rcsID); uErr != nil {
				stdlog.Println("Rcs MZ(RMGP) - ACK거절 Update 에러 :", uErr)
			}
		} else {
			stdlog.Printf("Rcs MZ(RMGP) - ACK 성공 [rcs_id=%s, group=%s, msgid=%s]", item.rcsID, item.msgGroupID, item.msgID)
		}
	}

	stdlog.Println("Rcs MZ(RMGP) - 발송 요청 및 ACK 처리 : ", len(sendList), " 건 완료")
	time.Sleep(time.Millisecond * 500)
}

// RMGP v1.2.0 단일 RCS 패킷 조립 후 전송 및 ACK 수신
func sendRcsViaRMGP(pkt RmgpRcsPacket) (code string, dataMsg string, err error) {
	mzSendSession.mu.Lock()
	defer mzSendSession.mu.Unlock()

	if err := mzSendSession.ensureConnected(); err != nil {
		return "", "", err
	}

	var buf bytes.Buffer
	buf.WriteString("BEGIN RCS\r\n")

	mzSendSession.writeField(&buf, "TYPE", pkt.Type)
	mzSendSession.writeField(&buf, "KEY", config.Conf.MZRCSPREFIX + pkt.Key)
	mzSendSession.writeField(&buf, "PHONE", pkt.Phone)
	mzSendSession.writeField(&buf, "CALLBACK", pkt.Callback)
	mzSendSession.writeField(&buf, "HEADER", pkt.Header) // 항상 "0"

	// 💡 v1.2.0 MESSAGE: JSON 전체를 줄바꿈 없이 한 줄로 전송
	if pkt.Message != "" {
		if MzUseEncryption && len(mzSendSession.aesKey) == 16 {
			encMsg, encErr := rmgpEncryptBase64(pkt.Message, mzSendSession.aesKey)
			if encErr != nil {
				return "", "", encErr
			}
			writeChunkedLines(&buf, "MESSAGE", encMsg)
		} else {
			buf.WriteString("MESSAGE:")
			buf.WriteString(pkt.Message)
			buf.WriteString("\r\n")
		}
	}

	mzSendSession.writeField(&buf, "AGENCYID", pkt.AgencyID)
	mzSendSession.writeField(&buf, "AGENCYKEY", pkt.AgencyKey)
	mzSendSession.writeField(&buf, "BRID", pkt.BrID)
	mzSendSession.writeField(&buf, "BRKEY", pkt.BrKey)
	mzSendSession.writeField(&buf, "MSGBID", pkt.MsgbID)
	mzSendSession.writeField(&buf, "EXPIRYOPT", pkt.ExpiryOpt)
	buf.WriteString("END\r\n")

	// 디버깅용 실제 전송 패킷 확인
	// config.Stdlog.Println("Rcs MZ(RMGP) SEND PACKET:\n" + buf.String())

	// 패킷 Write
	_ = mzSendSession.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, writeErr := mzSendSession.conn.Write(buf.Bytes()); writeErr != nil {
		mzSendSession.closeConn()
		return "", "", writeErr
	}

	// ACK 대기
	for {
		frame, readErr := mzSendSession.readFrame(10 * time.Second)
		if readErr != nil {
			mzSendSession.closeConn()
			return "", "", readErr
		}

		if frame.Header == "PING" {
			pong := fmt.Sprintf("BEGIN PONG\r\nKEY:%s\r\nEND\r\n", frame.Data["KEY"])
			_, _ = mzSendSession.conn.Write([]byte(pong))
			continue
		}

		if frame.Header == "ACK" {
			return frame.Data["CODE"], frame.Data["DATA"], nil
		}
	}
}