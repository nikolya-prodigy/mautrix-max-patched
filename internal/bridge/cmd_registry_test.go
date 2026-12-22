package bridge

import "testing"

func TestNormalizeCommand(t *testing.T) {
	for input, want := range map[string]string{
		"Чаты":                             "чаты",
		"ЧАТЫ":                             "чаты",
		"  /СтАтУс  ":                      "статус",
		"!История 20":                      "история 20",
		"!OnLine":                          "online",
		"Пароль\u00a0SeCrEt-XЯ":            "пароль SeCrEt-XЯ",
		"  /Password  Aa  Bb  ":            "password Aa  Bb",
		"Имя Иван Иванов":                  "имя Иван Иванов",
		"Создать https://max.ru/join/AbCd": "создать https://max.ru/join/AbCd",
		"чаты":                             "чаты",
	} {
		if got := normalizeCommand(input); got != want {
			t.Errorf("normalizeCommand(%q) = %q, want %q", input, got, want)
		}
	}
}
