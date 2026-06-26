module github.com/sopranoworks/npmgo/esbuildplugin

go 1.26

require (
	github.com/evanw/esbuild v0.28.1
	github.com/sopranoworks/npmgo v0.1.0
)

require golang.org/x/sys v0.0.0-20220715151400-c0bba94af5f8 // indirect

replace github.com/sopranoworks/npmgo => ../
