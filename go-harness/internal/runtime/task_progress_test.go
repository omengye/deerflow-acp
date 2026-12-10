package runtime

import "testing"

func TestStandaloneProgressQuestions(t *testing.T) {
	for _, text := range []string{"检查下构建完成了吗？", "告诉我当前构建进度", "现在编译到哪一步了？", "请问，现在构建是否已经完成？", "查看一下后台构建的情况", "APK 出来了吗？", "/status", "How is the build going?", "Is the build done?"} {
		if !isProgressQuestion(text) {
			t.Errorf("missed status request %q", text)
		}
	}
	for _, text := range []string{"检查下构建完成了吗？然后重新打包", "构建完成后停止子任务", "Stop the build", "/status and restart", "请修复构建"} {
		if isProgressQuestion(text) {
			t.Errorf("would swallow instruction %q", text)
		}
	}
}
