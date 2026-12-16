module github.com/KirillYuzh/Gobellim/examples/web

go 1.24.0

require (
	github.com/KirillYuzh/Gobellim v0.0.0
	github.com/KirillYuzh/Gobellim/plugins/mcp/client v0.0.0
	github.com/KirillYuzh/Gobellim/plugins/model/gigachat v0.0.0
)

replace (
	github.com/KirillYuzh/Gobellim => ../..
	github.com/KirillYuzh/Gobellim/plugins/mcp/client => ../../plugins/mcp/client
	github.com/KirillYuzh/Gobellim/plugins/model/gigachat => ../../plugins/model/gigachat
)
