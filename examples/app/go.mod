module github.com/KirillYuzh/Gobellim/examples/app

go 1.24.0

require (
	github.com/KirillYuzh/Gobellim v0.0.0
	github.com/KirillYuzh/Gobellim/plugins/model/gigachat v0.0.0
)

replace github.com/KirillYuzh/Gobellim => ../..

replace github.com/KirillYuzh/Gobellim/plugins/model/gigachat => ../../plugins/model/gigachat
