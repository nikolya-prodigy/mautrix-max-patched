# Обновление форка mautrix-max

Рабочая ветка форка — `patch/manual-portals` в `origin`. Источник обновлений — `upstream/main` из [papaklim/mautrix-max](https://github.com/papaklim/mautrix-max). Для каждого обновления сохраняйте общий merge-коммит с двумя родителями. Тогда Git использует уже принятую версию оригинала как базу для следующего сравнения.

## Посмотреть изменения

После клонирования форка добавьте оригинал, если он ещё не настроен.

```bash
git remote get-url upstream || git remote add upstream https://github.com/papaklim/mautrix-max.git
```

```bash
git fetch origin
git fetch upstream
git switch patch/manual-portals
git merge --ff-only origin/patch/manual-portals
git log --oneline HEAD..upstream/main
git diff --stat HEAD...upstream/main
```

Если список коммитов пуст, новых изменений нет. Перед слиянием проверьте `git status --short`. Личные заметки, параметры сервера и секреты остаются вне коммитов.

## Проверить слияние в отдельной ветке

```bash
git switch -c "sync/upstream-$(git rev-parse --short upstream/main)"
git merge --no-ff --no-commit upstream/main
git diff --name-only --diff-filter=U
```

Разберите каждый конфликт и добавьте только проверенные файлы через `git add -- <путь>`. Проверьте и изменения, которые Git объединил автоматически. Обновите ссылку на коммит оригинала и дату изменений в обоих README, а также записи в `CHANGELOG.md`. Добавьте эти файлы через `git add README.md README.ru.md CHANGELOG.md`. Для отмены незавершённого слияния есть `git merge --abort`.

- Проверьте вход, скрытые диалоги, ручное подключение групп и выход из Matrix без удаления переписки в MAX.
- Проверьте изоляцию имён, лимиты авторов и учёт виртуальных пользователей при совпадающих контактах.
- При обязательном шифровании проверьте отправителя, шифрование файлов и превью. Запустите тесты с FFmpeg, чтобы не пропустить проверки медиа.
- Сохраните сборку обеих программ в Docker, включая `max-cleanup`.

```bash
git diff --cached --stat
git diff --cached --check
go vet ./...
go test -race ./...
git commit -m "Merge upstream/main into patch/manual-portals"
git merge-base --is-ancestor upstream/main HEAD
git switch patch/manual-portals
git merge --ff-only "sync/upstream-$(git rev-parse --short upstream/main)"
git push origin patch/manual-portals
```

После проверки закрепите полный SHA в Ansible. Если обновление неудачно, верните предыдущий образ с учётом совместимости базы данных. Публичную историю сохраняйте без принудительной перезаписи.

## Изменения для оригинального проекта

Общие исправления оформляйте отдельно от настроек форка. Для предложения исправления создайте ветку от свежего `upstream/main` и перенесите только нужный коммит через `git cherry-pick`. Если исправление уже появилось у автора, сравните поведение и тесты перед отправкой.
