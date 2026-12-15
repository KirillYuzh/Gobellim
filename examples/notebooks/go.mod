module github.com/KirillYuzh/Gobellim/examples/notebooks

go 1.24.0

require (
	github.com/KirillYuzh/Gobellim v0.0.0
	github.com/KirillYuzh/Gobellim/plugins/audit/langfuse v0.0.0
	github.com/KirillYuzh/Gobellim/plugins/model/gigachat v0.0.0
)

replace (
	github.com/KirillYuzh/Gobellim => ../..
	github.com/KirillYuzh/Gobellim/plugins/audit/langfuse => ../../plugins/audit/langfuse
	github.com/KirillYuzh/Gobellim/plugins/model/gigachat => ../../plugins/model/gigachat
)
