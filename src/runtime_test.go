package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 模拟 5.12+ 版本化安装：根目录是启动器，真正运行时在 versions/<ver> 下。
func writeRuntimeFixture(t *testing.T, root string) {
	t.Helper()
	put := func(rel, content string) string {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	exe := func(rel string) string {
		p := put(rel, "fixture")
		_ = os.Chmod(p, 0755)
		return p
	}
	exe("WorkBuddy.exe") // 启动器：同目录没有 resources/app.asar
	put("activation.record", "WB-ACTIVATION-1\n5\nhealthy\n5.12.1\n-\n0\n")
	put(".blocked-version", "5.12.3\n")
	for _, v := range []string{"5.12.1", "5.12.3"} {
		exe("versions/" + v + "/WorkBuddy-app.exe")
		exe("versions/" + v + "/WorkBuddyUpdateService.exe")
		put("versions/"+v+"/resources/app.asar", "asar")
		put("versions/"+v+"/.versioned-layout-complete.json", "{}")
	}
	exe("versions/.5.12.3.stub/WorkBuddy.exe") // 回滚残留，应忽略
}

func TestVersionedRuntimesPrefersActive(t *testing.T) {
	root := t.TempDir()
	writeRuntimeFixture(t, root)
	got := versionedRuntimes(root)
	if len(got) != 2 {
		t.Fatalf("候选数量异常: %v", got)
	}
	if filepath.Base(filepath.Dir(got[0])) != "5.12.1" {
		t.Fatalf("未优先选择激活版本: %v", got)
	}
	if filepath.Base(filepath.Dir(got[1])) != "5.12.3" {
		t.Fatalf("被回滚版本未排在后面: %v", got)
	}
	for _, p := range got {
		if !strings.EqualFold(filepath.Base(p), "WorkBuddy-app.exe") {
			t.Fatalf("误把辅助程序当主运行时: %s", p)
		}
		if strings.Contains(p, ".stub") {
			t.Fatalf("误收回滚残留目录: %s", p)
		}
	}
}

func TestRuntimeHasAsarRejectsLauncher(t *testing.T) {
	root := t.TempDir()
	writeRuntimeFixture(t, root)
	if runtimeHasAsar(filepath.Join(root, "WorkBuddy.exe")) {
		t.Fatal("启动器没有 app.asar，不应被当作完整 Electron 运行时")
	}
	app := filepath.Join(root, "versions", "5.12.1", "WorkBuddy-app.exe")
	if !runtimeHasAsar(app) {
		t.Fatal("版本目录里的主程序应被识别为完整运行时")
	}

	mac := t.TempDir()
	macExe := filepath.Join(mac, "Contents", "MacOS", "WorkBuddy")
	if err := os.MkdirAll(filepath.Dir(macExe), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mac, "Contents", "Resources"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mac, "Contents", "Resources", "app.asar"), []byte("asar"), 0644); err != nil {
		t.Fatal(err)
	}
	if !runtimeHasAsar(macExe) {
		t.Fatal("macOS bundle 布局应被识别")
	}
}

func TestFindRuntimeExeSkipsUpdater(t *testing.T) {
	root := t.TempDir()
	writeRuntimeFixture(t, root)
	dir := filepath.Join(root, "versions", "5.12.1")
	got := findRuntimeExe(dir)
	if !strings.EqualFold(filepath.Base(got), "WorkBuddy-app.exe") {
		t.Fatalf("主程序选择异常: %s", got)
	}
}

func TestRuntimeVersionParsing(t *testing.T) {
	if _, ok := parseVersion("5.12.3"); !ok {
		t.Fatal("合法版本号应通过")
	}
	for _, bad := range []string{"", "5", "5.12.3.stub", "../evil", "v5.12.3", "5.12.3.4.5"} {
		if _, ok := parseVersion(bad); ok {
			t.Fatalf("非法版本号未被拒绝: %q", bad)
		}
	}
	a, _ := parseVersion("5.12.10")
	b, _ := parseVersion("5.12.3")
	if compareVersion(a, b) <= 0 {
		t.Fatal("版本号应按数值分段比较")
	}
	c, _ := parseVersion("5.12")
	if compareVersion(a, c) <= 0 {
		t.Fatal("分段更多的版本应更大")
	}
}

func TestFindWorkbuddyRuntimesOverride(t *testing.T) {
	root := t.TempDir()
	writeRuntimeFixture(t, root)
	app := filepath.Join(root, "versions", "5.12.1", "WorkBuddy-app.exe")

	t.Setenv("WORKBUDDY_EXE", app)
	got, err := findWorkbuddyRuntimes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || !strings.EqualFold(got[0], app) {
		t.Fatalf("WORKBUDDY_EXE 未排在最前: %v", got)
	}
	for _, p := range got {
		if strings.EqualFold(filepath.Base(p), "WorkBuddyUpdateService.exe") ||
			strings.Contains(p, ".stub") {
			t.Fatalf("候选里混入了不该出现的路径: %s", p)
		}
	}

	t.Setenv("WORKBUDDY_EXE", filepath.Join(root, "missing.exe"))
	_, err = findWorkbuddyRuntimes()
	ae, ok := err.(*authError)
	if !ok || ae.reason != "INVALID_RUNTIME_PATH" {
		t.Fatalf("无效覆盖路径的错误分类异常: %v", err)
	}
}

// 旧版客户端：没有 versions/，甚至没有 resources/app.asar，
// 根目录的 WorkBuddy.exe 必须仍是首选，不能因为新增的版本化探测而丢失。
func TestLegacyRuntimeStillPreferred(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "WorkBuddy.exe")
	if err := os.WriteFile(exe, []byte("legacy"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(exe, 0755)

	preferred, _ := collectRuntimeCandidates([]string{root})
	if len(preferred) == 0 || !strings.EqualFold(preferred[0], exe) {
		t.Fatalf("旧版布局主程序未排在最前: preferred=%v", preferred)
	}
	t.Setenv("WORKBUDDY_EXE", exe)
	got, err := findWorkbuddyRuntimes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || !strings.EqualFold(got[0], exe) {
		t.Fatalf("旧版客户端路径未被保留: %v", got)
	}
}

// 新版布局下启动器不被排除，只是降级到末尾，作为兜底保留。
func TestLauncherDemotedNotDropped(t *testing.T) {
	root := t.TempDir()
	writeRuntimeFixture(t, root)
	launcher := filepath.Join(root, "WorkBuddy.exe")
	preferred, legacy := collectRuntimeCandidates([]string{root})

	if len(preferred) == 0 ||
		!strings.EqualFold(filepath.Base(preferred[0]), "WorkBuddy-app.exe") {
		t.Fatalf("版本化主程序未排在最前: %v", preferred)
	}
	for _, p := range preferred {
		if strings.EqualFold(p, launcher) {
			t.Fatalf("启动器不应出现在优先候选里: %v", preferred)
		}
	}
	found := false
	for _, p := range legacy {
		if strings.EqualFold(p, launcher) {
			found = true
		}
	}
	if !found {
		t.Fatalf("启动器被丢弃，旧版兜底能力丢失: legacy=%v", legacy)
	}
}

// 单候选超时必须与原来的实现一致，避免旧版在慢机器上提前判超时。
func TestHelperAttemptTimeoutUnchanged(t *testing.T) {
	if helperAttemptTimeout != authHelperTimeout {
		t.Fatalf("单候选超时被改动: %v vs %v", helperAttemptTimeout, authHelperTimeout)
	}
}

// 模拟新版 Electron 运行时：写出合法 probe 回复后进程常驻不退出、stdout 不关闭。
// 旧实现用 io.ReadAll 等 EOF 会把正确回复误判成 HELPER_TIMEOUT；新实现增量解析，
// 应在拿到第一个完整 JSON 后立即成功。这条用例锁定该回归。
func TestHelperRepliesWithoutExiting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("本机没有 node，跳过")
	}
	script := `let b='';process.stdin.on('data',d=>b+=d);process.stdin.on('end',()=>{
		process.stdout.write(JSON.stringify({version:1,ok:true,electron:'37.10.3'}));
		setInterval(()=>{},1000); // 写完不退出，模拟 Electron 37+ 行为
	});`
	startBudget("auto")
	begin := time.Now()
	reply, e := runHelperWithArgs(node, []string{"-e", script}, map[string]any{"operation": "probe"}, 5)
	if e != nil {
		t.Fatalf("写完不退出的运行时应被判定成功，实际: %v", e)
	}
	electron, _ := reply["electron"].(string)
	if electron != "37.10.3" {
		t.Fatalf("reply 内容异常: %v", reply)
	}
	if time.Since(begin) > 3*time.Second {
		t.Fatalf("不应等到超时才返回，耗时 %s", time.Since(begin))
	}
}

// 纯函数：stdout 前置日志噪声 + 分片/未凑齐时的解析行为。
func TestFirstJSONReply(t *testing.T) {
	for _, tc := range []struct {
		buf  string
		want string
		ok   bool
	}{
		{`{"version":1,"ok":true}`, `{"version":1,"ok":true}`, true},
		{`activation-log noise {"version":1,"ok":true}` + "\n", `{"version":1,"ok":true}`, true},
		{`{"version":1,`, "", false}, // 尚未凑齐
		{"noise {bad} {\"version\":1}", `{"version":1}`, true},
		{"no json at all", "", false},
	} {
		raw, ok := firstJSONReply([]byte(tc.buf))
		if ok != tc.ok {
			t.Fatalf("firstJSONReply(%q) ok=%v want=%v", tc.buf, ok, tc.ok)
		}
		if ok && strings.TrimSpace(string(raw)) != tc.want {
			t.Fatalf("firstJSONReply(%q) = %q want %q", tc.buf, raw, tc.want)
		}
	}
}
