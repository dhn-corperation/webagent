package rcs

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
	"webagent/src/config"
)

// 💡 RMGP 접속 설정 정보 (실제 발급받은 접속 IP:Port 및 계정으로 변경하거나 config에서 주입)
const (
	MzUseEncryption = false            // 암호화 프로토콜(AUTH) 사용 여부 (true: AES암호화, false: 평문)
)

type KtBodyStruct struct {
    Title       string `json:"title"`
    Description string `json:"description"`
}

// RMGP RCS 발송 데이터 구조체
type RmgpRcsPacket struct {
	Type      string // RCS(SMS), RCL(LMS), RCM(MMS), RCD(서술형)
	Key       string // 메시지 고유키 (rcs_id)
	Phone     string // 수신번호
	Callback  string // 발신번호
	Header    string // 광고표시 (0, 1)
	Subject   string // 제목
	Message   string // 본문
	Footer    string // 무료수신거부 (HEADER:1 일 때 필수)
	AgencyID  string // 대행사 아이디
	AgencyKey string // 대행사 키
	BrID      string // 브랜드 아이디
	BrKey     string // 브랜드 키
	MsgbID    string // 메시지베이스 아이디
	CpyAllow  string // 복사 허용 여부 (Y, N)
	Attach1   string // 첨부파일1
	Button    string // {"buttons":[...]} 형태의 JSON 원문
	ExpiryOpt string // 만료옵션 (1: 24h, 2: 40sec, 3: 3min, 4: 1h)
}

// RMGP 수신 프레임 (ACK, REPORT, PING, PONG 공통)
type RmgpFrame struct {
	Header string            // ACK, REPORT, PING, PONG
	Data   map[string]string // KEY:VALUE 맵
}

// TCP 세션 관리 구조체
type RmgpSession struct {
	mu      sync.Mutex
	conn    net.Conn
	reader  *bufio.Reader
	line    string // "SEND" 또는 "REPORT"
	aesKey  []byte // 암호화 모드일 때 생성된 16바이트 키
	isReady bool
}

type RmgpMessagePayload struct {
	Body    RmgpMessageBody `json:"body"`
	Buttons json.RawMessage `json:"buttons,omitempty"`
}

type RmgpMessageBody struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Media       string `json:"media,omitempty"`
}

// AES-128-CBC 암호화 + Base64 인코딩 (IV = 16바이트 0x00, PKCS7 Padding)
func rmgpEncryptBase64(plainText string, key []byte) (string, error) {
	if len(key) != 16 {
		return "", fmt.Errorf("invalid AES key length: %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	// PKCS7 Padding
	blockSize := block.BlockSize()
	origData := []byte(plainText)
	padding := blockSize - len(origData)%blockSize
	padText := bytes.Repeat([]byte{byte(padding)}, padding)
	origData = append(origData, padText...)

	iv := make([]byte, blockSize) // 0x00 16바이트
	crypted := make([]byte, len(origData))
	mode := cipher.NewCBCEncrypter(block, iv)
	mode.CryptBlocks(crypted, origData)

	return base64.StdEncoding.EncodeToString(crypted), nil
}

// 패스워드(8바이트) + 랜덤문자열(8바이트) 조합하여 16바이트 암호화 키 생성
func makeRmgpAesKey(password, randomStr string) []byte {
	p := []byte(password)
	if len(p) > 8 {
		p = p[:8]
	}
	r := []byte(randomStr)
	combined := append(p, r...)
	if len(combined) >= 16 {
		return combined[:16]
	}
	// 만약 16바이트 미만이면 0x00 패딩
	pad := make([]byte, 16-len(combined))
	return append(combined, pad...)
}

// Data Part 256바이트 제한 준수를 위한 라인 분할 헬퍼
// prefix 예: "MESSAGE:", "BUTTON:" -> 전체 라인(prefix + chunk + \r\n)이 256바이트 이내가 되도록 분할
func writeChunkedLines(buf *bytes.Buffer, key string, val string) {
	prefix := key + ":"
	maxChunkSize := 250 - len(prefix) // 256byte 제한에 여유분 확보

	data := []byte(val)
	for len(data) > 0 {
		chunkLen := maxChunkSize
		if len(data) < chunkLen {
			chunkLen = len(data)
		} else {
			// UTF-8 멀티바이트 문자가 중간에 잘리지 않도록 보정
			for chunkLen > 0 && (data[chunkLen]&0xC0) == 0x80 {
				chunkLen--
			}
			if chunkLen == 0 {
				chunkLen = maxChunkSize
			}
		}
		buf.WriteString(prefix)
		buf.Write(data[:chunkLen])
		buf.WriteString("\r\n")
		data = data[chunkLen:]
	}
}

// 일반 단일 필드를 버퍼에 기록 (암호화 여부 반영)
func (s *RmgpSession) writeField(buf *bytes.Buffer, key, val string) {
	if val == "" {
		return
	}
	if MzUseEncryption && len(s.aesKey) == 16 {
		encVal, err := rmgpEncryptBase64(val, s.aesKey)
		if err == nil {
			val = encVal
		}
	}
	writeChunkedLines(buf, key, val)
}

// BEGIN ~ END 프레임 1개 읽기
func (s *RmgpSession) readFrame(timeout time.Duration) (*RmgpFrame, error) {
	if s.conn == nil {
		return nil, fmt.Errorf("connection is nil")
	}
	_ = s.conn.SetReadDeadline(time.Now().Add(timeout))

	frame := &RmgpFrame{
		Data: make(map[string]string),
	}

	for {
		line, err := s.reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "BEGIN ") {
			frame.Header = strings.TrimSpace(strings.TrimPrefix(line, "BEGIN "))
			continue
		}
		if line == "END" {
			return frame, nil
		}

		// KEY:VALUE 파싱
		idx := strings.IndexByte(line, ':')
		if idx > 0 {
			k := strings.TrimSpace(line[:idx])
			v := strings.TrimSpace(line[idx+1:])
			frame.Data[k] = v
		}
	}
}

// 소켓 연결 및 AUTH -> CONNECT 핸드셰이크 수행
func (s *RmgpSession) ensureConnected() error {
	if s.conn != nil && s.isReady {
		return nil
	}
	s.closeConn()

	conn, err := net.DialTimeout("tcp", config.Conf.MZRCSADDR, 10*time.Second)
	if err != nil {
		return fmt.Errorf("RMGP dial error: %w", err)
	}
	s.conn = conn
	s.reader = bufio.NewReader(conn)

	// 1. 암호화 모드 사용 시 BEGIN AUTH 송신
	passToSend := config.Conf.MZRCSPASS
	if MzUseEncryption {
		authPkt := "BEGIN AUTH\r\nVERSION:RMGP/1.0.0/AES\r\nEND\r\n"
		_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := s.conn.Write([]byte(authPkt)); err != nil {
			s.closeConn()
			return err
		}

		ack, err := s.readFrame(10 * time.Second)
		if err != nil || ack.Header != "ACK" || ack.Data["CODE"] != "100" {
			s.closeConn()
			return fmt.Errorf("RMGP AUTH failed: %+v, err: %v", ack, err)
		}

		// DATA 필드의 16바이트 랜덤 문자열로 AES 키 생성 후 PASSWORD 암호화
		randStr := ack.Data["DATA"]
		s.aesKey = makeRmgpAesKey(config.Conf.MZRCSPASS, randStr)
		encPass, err := rmgpEncryptBase64(config.Conf.MZRCSPASS, s.aesKey)
		if err != nil {
			s.closeConn()
			return err
		}
		passToSend = encPass
	}

	// 2. BEGIN CONNECT 송신
	connPkt := fmt.Sprintf(
		"BEGIN CONNECT\r\nUSERNAME:%s\r\nPASSWORD:%s\r\nLINE:%s\r\nVERSION:%s\r\nEND\r\n",
		config.Conf.MZRCSUSER, passToSend, s.line, config.Conf.MZRCSVER,
	)
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := s.conn.Write([]byte(connPkt)); err != nil {
		s.closeConn()
		return err
	}

	ack, err := s.readFrame(10 * time.Second)
	if err != nil || ack.Header != "ACK" || ack.Data["CODE"] != "100" {
		s.closeConn()
		return fmt.Errorf("RMGP CONNECT(%s) failed: %+v, err: %v", s.line, ack, err)
	}

	s.isReady = true
	return nil
}

func (s *RmgpSession) closeConn() {
	s.isReady = false
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}