# Contributing

Thank you for looking. A few things work differently here, because this repository is a published copy of part of the app's source.

## How a pull request lands

1. Open it here, against `main`. CI builds and tests it.
2. A maintainer reviews it. If it is accepted, the change is applied to the internal source with you as its author, tested there with the rest of the app, and released.
3. The next sync to this repository brings it back; the pull request is then closed with a link to that sync. It is not merged here directly, so "closed" with a link means it landed.

## Before you open one

- **Sign off every commit** (`git commit -s`, the [Developer Certificate of Origin](https://developercertificate.org/)).
- **Sign the contributor agreement** when the CLA bot asks on your first pull request. It lets NexusMail ship your change in the app; you keep the copyright to your work.
- Keep it to what this repository holds. `audit/` holds excerpts and is not changed by pull requests; describe the change in an issue instead.
- Run the tests: `go test -tags sqlite_fts5 ./...`; `npm ci && npm test` in `web/`; `docker compose build` for the image; and for Swift `swift test --package-path apple/Packages/<Package>` after `TARGETS=macos bash scripts/build-apple-mailcore.sh`.
- No mail content, real addresses, tokens or logs from your own account in code, tests or the description.

## Issues

Bugs, ideas and privacy questions are all welcome, including about the app's interface. Security issues go through [SECURITY.md](SECURITY.md), not an issue.

## License

By contributing you agree that your contribution is licensed under the repository's [license](LICENSE.md) (FSL-1.1-ALv2) and under the contributor agreement.

## 中文

- PR 在这里提交，CI 会编译和测试。被接受后，改动以你为作者应用到内部源码，和 App 其他部分一起测试、发布；下次同步回来后，这个 PR 会附上同步链接再关闭——关闭并附链接就表示已经合入。
- 每个提交都要 `git commit -s` 签名（DCO）；第一次提 PR 时按机器人的提示签署贡献者协议，它让 NexusMail 能把你的改动发布到 App 里，著作权仍归你。
- `audit/` 是摘录，不通过 PR 修改；需要改的话请提 issue。
- 代码、测试和描述里不要出现邮件内容、真实地址、令牌或你自己账号的日志。
