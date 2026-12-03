module billioncontext

go 1.26.3

require (
	github.com/GenshIv/silentjson/v2 v2.1.5
	github.com/jackc/pgx/v5 v5.13.0
	golang.org/x/image v0.32.0
	golang.org/x/text v0.41.0
)

require (
	github.com/GenshIv/intHache v1.0.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
)

replace github.com/GenshIv/silentjson/v2 => ./third_party/silentjson
