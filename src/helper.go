// helper.go — 内嵌 JS 凭据助手及其子进程管理。
//
// 固定代码只在 argv 中，加密字段走 stdin；密钥不出客户端子进程，stdout 只返回
// 受约束的 JSON。所有管道与截止时间都有上限，原始助手输出不进入日志。
package main

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strings"
	"time"
)

const authHelperJS = `
'use strict';
const crypto = require('crypto');
const inputLimit = 65536;
const failure = reason => { throw {reason}; };
const object = x => x !== null && typeof x === 'object' && !Array.isArray(x);
function base64(value, length) {
  if (typeof value !== 'string' || value.length > inputLimit) failure('INVALID_FORMAT');
  const bytes = Buffer.from(value, 'base64');
  if (bytes.toString('base64') !== value || (length !== undefined && bytes.length !== length))
    failure('INVALID_FORMAT');
  return bytes;
}
function utf8(bytes) {
  const text = bytes.toString('utf8');
  if (!Buffer.from(text, 'utf8').equals(bytes)) failure('INVALID_FORMAT');
  return text;
}
function decode(value) {
  if (!object(value) || Object.keys(value).sort().join(',') !== '$wbEncrypted,envelope' || value.$wbEncrypted !== 1)
    failure('UNSUPPORTED_ENVELOPE');
  let envelope;
  try { envelope = JSON.parse(utf8(base64(value.envelope))); }
  catch (e) { failure(e.reason || 'INVALID_FORMAT'); }
  if (!object(envelope) || !Number.isInteger(envelope.suite)) failure('INVALID_FORMAT');
  if (envelope.suite !== 1) failure('UNSUPPORTED_ENVELOPE');
  if (Object.keys(envelope).sort().join(',') !== 'authTag,ciphertext,keyId,nonce,suite' ||
      typeof envelope.keyId !== 'string' || !/^[0-9a-f]{16}$/.test(envelope.keyId)) failure('INVALID_FORMAT');
  return {keyId: envelope.keyId, nonce: base64(envelope.nonce, 12),
    tag: base64(envelope.authTag, 16), ciphertext: base64(envelope.ciphertext)};
}
function nativeStorage() {
  try {
    const storage = process._linkedBinding('electron_browser_workbuddy_storage');
    if (typeof storage.loggerGet !== 'function') failure('RUNTIME_UNAVAILABLE');
    return storage;
  } catch (_) { failure('RUNTIME_UNAVAILABLE'); }
}
function decrypt(envelope) {
  let payload;
  try { payload = JSON.parse(nativeStorage().loggerGet()); }
  catch (_) { failure('RUNTIME_UNAVAILABLE'); }
  let key;
  let plaintext;
  try {
    if (!object(payload) || payload.version !== 1) failure('RUNTIME_UNAVAILABLE');
    let secret;
    try { secret = base64(payload.atRestSecretKey, 32); }
    catch (_) { failure('RUNTIME_UNAVAILABLE'); }
    const empty = secret.every(b => b === 0);
    secret.fill(0);
    if (empty) failure('RUNTIME_UNAVAILABLE');
    key = crypto.createHash('sha256').update(payload.atRestSecretKey, 'utf8').digest();
    payload = null;
    if (crypto.createHash('sha256').update(key).digest('hex').slice(0, 16) !== envelope.keyId)
      failure('KEY_MISMATCH');
    const lp = s => {
      const bytes = Buffer.from(s, 'utf8');
      const length = Buffer.alloc(4); length.writeUInt32BE(bytes.length);
      return Buffer.concat([length, bytes]);
    };
    const aad = Buffer.concat([Buffer.from('WB-AAD\0', 'ascii'), Buffer.from([1]),
      lp('WBEV1'), lp('sym-v1'), Buffer.from([0, 0, 0, 1]), lp(envelope.keyId), Buffer.from([2, 0, 0])]);
    try {
      const cipher = crypto.createDecipheriv('aes-256-gcm', key, envelope.nonce, {authTagLength: 16});
      cipher.setAAD(aad); cipher.setAuthTag(envelope.tag);
      plaintext = Buffer.concat([cipher.update(envelope.ciphertext), cipher.final()]);
    } catch (_) { failure('DECRYPT_FAILED'); }
    const token = utf8(plaintext);
    if (!token.length || token.length > 32768 || !/^[A-Za-z0-9._~+\/-]+=*$/.test(token))
      failure('INVALID_FORMAT');
    return token;
  } finally {
    if (key) key.fill(0);
    if (plaintext) plaintext.fill(0);
  }
}
let chunks = [], size = 0;
function reply(value) {
  process.stdout.write(JSON.stringify({version: 1, ...value}), () => process.exit(value.ok ? 0 : 1));
}
process.stdin.on('data', chunk => {
  size += chunk.length;
  if (size > inputLimit) reply({ok: false, reason: 'INVALID_FORMAT'});
  else chunks.push(chunk);
});
process.stdin.on('error', () => reply({ok: false, reason: 'HELPER_PROTOCOL'}));
process.stdin.on('end', () => {
  try {
    const request = JSON.parse(utf8(Buffer.concat(chunks))); chunks = [];
    if (!object(request) || request.version !== 1) failure('HELPER_PROTOCOL');
    if (request.operation === 'probe') {
      nativeStorage();
      if (!crypto.getCiphers().includes('aes-256-gcm')) failure('RUNTIME_UNAVAILABLE');
      reply({ok: true, electron: process.versions.electron || 'unknown'});
    } else if (request.operation === 'decrypt') {
      reply({ok: true, accessToken: decrypt(decode(request.value))});
    } else failure('HELPER_PROTOCOL');
  } catch (e) {
    const reasons = ['INVALID_FORMAT','UNSUPPORTED_ENVELOPE','RUNTIME_UNAVAILABLE',
      'KEY_MISMATCH','DECRYPT_FAILED','HELPER_PROTOCOL'];
    reply({ok: false, reason: reasons.includes(e.reason) ? e.reason : 'HELPER_PROTOCOL'});
  }
});
`

func runAuthHelper(exe string, request map[string]any) (map[string]any, error) {
	return runAuthHelperWithTimeout(exe, request, authHelperTimeout)
}

func runAuthHelperWithTimeout(exe string, request map[string]any, limit float64) (map[string]any, error) {
	return runHelperWithArgs(exe, []string{"-e", authHelperJS}, request, limit)
}

// runHelperWithArgs 是助手协议的唯一实现；args 单独传入便于测试注入模拟运行时。
func runHelperWithArgs(exe string, args []string, request map[string]any, limit float64) (map[string]any, error) {
	payload := map[string]any{"version": 1}
	for k, v := range request {
		payload[k] = v
	}
	data, err := json.Marshal(payload)
	if err != nil || len(data) > authInputLimit {
		return nil, newAuthError("INVALID_FORMAT", "")
	}
	timeout := math.Min(limit, budgetLeft())
	if timeout <= 0 {
		return nil, newAuthError("HELPER_TIMEOUT", "")
	}

	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "NODE_") || strings.HasPrefix(upper, "ELECTRON_") ||
			strings.HasPrefix(upper, "WORKBUDDY_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "ELECTRON_RUN_AS_NODE=1")

	cmd := exec.Command(exe, args...)
	cmd.Env = env
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, newAuthError("RUNTIME_UNAVAILABLE", "")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, newAuthError("RUNTIME_UNAVAILABLE", "")
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, newAuthError("RUNTIME_UNAVAILABLE", "")
	}
	if err := cmd.Start(); err != nil {
		return nil, newAuthError("RUNTIME_UNAVAILABLE", "")
	}

	// 增量读取 stdout：只要收到第一个完整 JSON 回复就结束等待，不等管道 EOF，
	// 也不依赖子进程退出码。旧版客户端执行完会自行退出并关闭 stdout，新版
	// （Electron 37+ 的 5.13.x）写完回复后进程不退出、stdout 也不关闭——
	// 若沿用 io.ReadAll 等 EOF，会把已经拿到的正确回复误判成超时。
	replyC := make(chan []byte, 1)
	go func() {
		var buf bytes.Buffer
		chunk := make([]byte, 8192)
		for {
			n, readErr := stdout.Read(chunk)
			if n > 0 {
				buf.Write(chunk[:n])
				if raw, ok := firstJSONReply(buf.Bytes()); ok {
					replyC <- raw
					return
				}
				if buf.Len() > authOutputLimit {
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
	// stderr 仅排空，避免子进程因管道写满而阻塞；内容不参与判定。
	go func() {
		chunk := make([]byte, 4096)
		total := 0
		for {
			n, readErr := stderr.Read(chunk)
			total += n
			if readErr != nil || total > 8192 {
				return
			}
		}
	}()
	go func() {
		_, e := stdin.Write(data)
		_ = stdin.Close()
		_ = e
	}()

	var raw []byte
	timer := time.NewTimer(time.Duration(timeout * float64(time.Second)))
	select {
	case raw = <-replyC:
		timer.Stop()
	case <-timer.C:
		reapHelper(cmd)
		return nil, newAuthError("HELPER_TIMEOUT", "")
	}
	reapHelper(cmd)

	parsed, err := decodeJSON(raw)
	if err != nil {
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}
	reply, ok := parsed.(map[string]any)
	if !ok {
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}
	if version, ok := jsonInteger(reply["version"]); !ok || version != 1 {
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}
	// 以回复内容为准，不再看退出码：新版运行时会被主动结束，没有正常退出码。
	// 旧版运行时回复一致，判定结果不变。
	if okValue, isBool := reply["ok"].(bool); isBool && !okValue {
		reason, _ := reply["reason"].(string)
		if _, known := authReasons[reason]; known {
			return nil, newAuthError(reason, "")
		}
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}
	okValue, isBool := reply["ok"].(bool)
	if !isBool || !okValue {
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}

	operation, _ := request["operation"].(string)
	switch operation {
	case "decrypt":
		if len(reply) != 3 || !validToken(reply["accessToken"]) {
			return nil, newAuthError("HELPER_PROTOCOL", "")
		}
		if _, exists := reply["accessToken"]; !exists {
			return nil, newAuthError("HELPER_PROTOCOL", "")
		}
	case "probe":
		electron, isStr := reply["electron"].(string)
		if len(reply) != 3 || !isStr || !electronRe.MatchString(electron) {
			return nil, newAuthError("HELPER_PROTOCOL", "")
		}
	default:
		return nil, newAuthError("HELPER_PROTOCOL", "")
	}
	return reply, nil
}

// firstJSONReply 从累积的 stdout 字节里找出第一个完整 JSON 对象。
// 运行时可能先输出非 JSON 的启动日志，也可能分多次写到管道，因此逐字节
// 跳过前缀、只解析能构成合法对象的片段；没凑齐就返回 false 继续读取。
func firstJSONReply(buf []byte) ([]byte, bool) {
	for i := 0; i < len(buf); i++ {
		if buf[i] != '{' {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(buf[i:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			continue // 尚未凑齐或被前缀干扰，试下一个 '{'
		}
		var probe map[string]any
		if err := json.Unmarshal(raw, &probe); err == nil {
			return raw, true
		}
	}
	return nil, false
}

// reapHelper 主动结束 helper 子进程并回收资源，等待有上限，避免进程不退出
// （新版 Electron 写完回复后常驻）拖住主流程。旧版进程通常已自行退出，
// Kill 返回错误也无妨。
func reapHelper(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// 客户端升级后目录结构可能变化（例如启动器与 Electron 主程序分离），
// 逐个尝试候选用真实请求验证，只有能正确完成协议/解密的运行时才会被采用。
// 单候选超时沿用原来的 10 秒，避免旧版客户端在慢机器上被提前判超时。
const helperAttemptTimeout = authHelperTimeout

func authErrorPriority(reason string) int {
	switch reason {
	case "KEY_MISMATCH", "DECRYPT_FAILED":
		return 5
	case "RUNTIME_UNAVAILABLE":
		return 4
	case "HELPER_TIMEOUT":
		return 3
	case "HELPER_PROTOCOL":
		return 2
	default:
		return 1
	}
}

// runAuthHelperAcross 返回第一个成功的回复与实际使用的运行时路径。
// 全部失败时返回信息量最大的那个错误，避免笼统的 HELPER_PROTOCOL 掩盖真实原因。
func runAuthHelperAcross(request map[string]any) (map[string]any, string, error) {
	runtimes, err := findWorkbuddyRuntimes()
	if err != nil {
		return nil, "", err
	}
	var best *authError
	for _, exe := range runtimes {
		if budgetLeft() <= 2 {
			break
		}
		reply, e := runAuthHelperWithTimeout(exe, request, helperAttemptTimeout)
		if e == nil {
			return reply, exe, nil
		}
		ae, ok := e.(*authError)
		if !ok {
			ae = newAuthError("RUNTIME_UNAVAILABLE", "")
		}
		if best == nil || authErrorPriority(ae.reason) > authErrorPriority(best.reason) {
			best = ae
		}
	}
	if best != nil {
		return nil, "", best
	}
	return nil, "", newAuthError("RUNTIME_NOT_FOUND", "")
}
