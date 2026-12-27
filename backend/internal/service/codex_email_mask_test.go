package service

import "testing"

func TestCodexMaskedEmail(t *testing.T) {
	for in, want := range map[string]string{
		"alice@qq.com": "al***@qq.com", "abc@163.com": "a***@163.com", "a@qq.com": "a***@qq.com",
		"张三丰@qq.com": "张***@qq.com", "": "", "noat": "", "@qq.com": "", "a b@qq.com": "",
	} {
		if got := CodexMaskedEmail(in); got != want {
			t.Errorf("CodexMaskedEmail(%q) = %q, want %q", in, got, want)
		}
	}
}
