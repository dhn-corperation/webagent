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
			config.Stdlog.Println("Rcs MZ(RMGP) - process가 15초 후에 종료")
			time.Sleep(15 * time.Second)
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
	defer reqrows.Close()

	resinsStrs := []string{}
	resinsValues := []interface{}{}
	resinsquery := `INSERT IGNORE INTO RCS_MESSAGE_RESULT(
		rcs_id, msg_id, user_contact, schedule_type, msg_group_id, msg_service_type,
		chatbot_id, agency_id, messagebase_id, service_type, expiry_option, header,
		footer, copy_allowed, body, buttons, status, sentTime, timestamp, error, proc, platform, brand_id
	) VALUES %s`

	delrcsids := []interface{}{}
	var procCount int = 0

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

		// 1. TYPE 매핑 (RCS: SMS, RCL: LMS, RCM: MMS, RCD: 서술형 템플릿)
		// 1. TYPE 및 기본 MSGBID 매핑
		rmgpType := "RCS"
		svcType := strings.ToUpper(serviceType.String)
		if strings.Contains(svcType, "LMS") {
			rmgpType = "RCL"
		} else if strings.Contains(svcType, "MMS") {
			rmgpType = "RCM"
		}

		// 2. PHONE 숫자만 추출 (하이픈/공백 제거)
		cleanPhone := strings.NewReplacer("-", "", " ", "").Replace(userContact.String)

		// 3. EXPIRYOPT 매핑 (1: 24h, 2: 40sec, 3: 3min, 4: 1h)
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
			// 💡 통합 SMS(RCS / RPSSAXX001)는 title 미지원이므로 RCL, RCM일 때만 title 세팅
			if rmgpType != "RCS" {
				if v, ok := parsedBody["title"].(string); ok {
					msgBody.Title = v
				}
			}
			// 💡 통합 MMS(RCM)인 경우 media에 maapfile://{fileKey} 세팅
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

		// 5. BUTTON 처리: Base64 없이 MESSAGE JSON 내부 buttons 배열로 압축(줄바꿈 제거)하여 삽입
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
		msgJsonStr := strings.TrimRight(jsonBuf.String(), "\r\n") // Encode가 붙이는 끝 개행 제거

		pkt := RmgpRcsPacket{
			Type:      rmgpType,
			Key:       rcsID,
			Phone:     cleanPhone,
			Callback:  chatbotID.String,
			Header:    "0", // 💡 v1.2.0 규격: 광고 메시지도 무조건 0 고정
			Message:   msgJsonStr,
			AgencyID:  agencyID.String,
			AgencyKey: agencyKey.String,
			BrID:      brandId.String,
			BrKey:     brandKey.String,
			MsgbID:    messageBaseID.String,
			ExpiryOpt: expOpt,
		}

		// 7. RMGP TCP 전송 및 ACK 응답 수신
		code, dataMsg, sendErr := sendRcsViaRMGP(pkt)

		status := "200"
		proc := "N" // ACK 성공 시 'N'으로 넣어두고, 이후 REPORT 세션에서 최종 결과(1000 등) 수신 시 'P'로 업데이트
		errMsg := ""

		if sendErr != nil {
			status = "fail"
			proc = "P"
			errMsg = sendErr.Error()
			stdlog.Printf("Rcs MZ(RMGP) - 전송/수신 에러 [rcs_id=%s, group=%s]: %v", rcsID, msgGroupID.String, sendErr)
		} else if code != "100" {
			// ACK 거절 (300~500번대 에러) -> 즉시 실패 확정
			status = "fail"
			proc = "P"
			errMsg = fmt.Sprintf("[%s] %s", code, dataMsg)
			stdlog.Printf("Rcs MZ(RMGP) - ACK 거절 [rcs_id=%s, group=%s, code=%s, data=%s, msgid=%s]", rcsID, msgGroupID.String, code, dataMsg, msgID.String)
		} else {
			stdlog.Printf("Rcs MZ(RMGP) - ACK 성공 [rcs_id=%s, group=%s, msgid=%s]", rcsID, msgGroupID.String, msgID.String)
		}

		resinsStrs = append(resinsStrs, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,now(),now(),?,?,?,?)")
		resinsValues = append(resinsValues,
			rcsID, msgID.String, userContact.String, fmt.Sprintf("%d", scheduleType),
			msgGroupID.String, msgServiceType.String, chatbotID.String, agencyID.String,
			messageBaseID.String, serviceType.String, expiryOpt, header,
			footer.String, fmt.Sprintf("%d", copyAllowed), body.String, buttons.String,
			status, errMsg, proc, "MZ", brandId.String,
		)

		delrcsids = append(delrcsids, rcsID)
		procCount++
	}

	// 8. RCS_MESSAGE_RESULT 벌크 인서트
	if len(resinsStrs) > 0 {
		stmt := fmt.Sprintf(resinsquery, strings.Join(resinsStrs, ","))
		if _, err := db.Exec(stmt, resinsValues...); err != nil {
			stdlog.Println("Rcs MZ(RMGP) - Result Table Insert 오류 : " + err.Error())
		}
	}

	// 9. RCS_MESSAGE 원본 큐 삭제
	if len(delrcsids) > 0 {
		placeholders := strings.Repeat("?,", len(delrcsids)-1) + "?"
		delQuery := fmt.Sprintf("DELETE FROM RCS_MESSAGE WHERE rcs_id IN (%s)", placeholders)
		if _, err1 := db.Exec(delQuery, delrcsids...); err1 != nil {
			stdlog.Println("Rcs MZ(RMGP) - Delete 오류 발생 :", err1)
		}
	}

	if procCount > 0 {
		stdlog.Println("Rcs MZ(RMGP) - 발송 요청 및 ACK 처리 : ", procCount, " 건 완료")
	}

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