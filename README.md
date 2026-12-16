# gozstd7z

`gozstd7z` creates solid 7z archives in pure Go. It uses
[fastcompress](https://github.com/MetaCubeX/fastcompress) to compress file
data and the archive header with Zstandard. You can set both levels independently
in one command. The tool builds with `CGO_ENABLED=0` and runs without a
separate 7-Zip installation.

To extract an archive, use a reader that supports Zstandard in the 7z format,
such as [7-Zip ZS](https://github.com/mcmilk/7-Zip-zstd). The default settings
require Zstandard support for both the header and the file data.

## Installation

Install with Go 1.20 or later.

```sh
go install github.com/metacubex/gozstd7z@latest
```

From a local checkout, run `go build .` in the repository root to build the
executable there, or `go install .` to install your working copy.

## Usage

```text
gozstd7z a archive.7z [switches] <input>...
```

Run the command from the directory you want to use as the archive root.
This example packs the entire `assets/` directory alongside `index.html`.

```sh
gozstd7z a ../site.7z assets/ index.html
```

The following command collects every `.mrs` file under the current directory.

```sh
gozstd7z a ../BundleMRS.7z -m0=zstd -mx=22 -mhc=17 -r '*.mrs'
```

The compression settings above are the defaults, so the same command can be
shortened to `gozstd7z a ../BundleMRS.7z -r '*.mrs'`.

Only the `a` command is supported. It creates a new archive and fails if the
output already exists or no files match. The output's parent directory must
exist. Input paths are relative to the current directory. Regular files,
including empty files, are stored with their relative paths. Symbolic links
and empty directories are skipped.

All non-empty files share one solid block. Extracting a file near the end
of the archive may require decompressing the data that precedes it.

## Compression

| Switch | Default | Effect |
| --- | --- | --- |
| `-m0=zstd` | Zstandard | The only supported compression method. |
| `-mx=N` | `22` | Set the file data compression level from 1 to 22. |
| `-mhc=N` | `17` | Set the header compression level from 1 to 22. |
| `-mhc=on`, `-mhc=off` | `on` | Use level 17 for the header or leave it uncompressed. File data still uses Zstandard. |
| `-mmt=N` | `GOMAXPROCS` | Limit workers for both encoders. Values are clamped to the range from 1 to `GOMAXPROCS`. |

`-mmt=off` selects one worker. `-mmt=on` uses the default. Thread expressions
such as `-mmtd2` (two fewer workers) and `-mmtp50u1` (half the default, rounded
down, plus one) are also accepted. Small inputs may fit in a single Zstandard
job even when more workers are available.

## File selection

Quote patterns so the shell passes them to `gozstd7z` unchanged. The examples
use single quotes for POSIX shells and PowerShell. Use double quotes in
Windows Command Prompt.

```sh
# Include JSON files recursively, except those under draft/.
gozstd7z a ../config.7z '-ir!*.json' '-x!draft/'

# Search only under geo/ and exclude one subtree.
gozstd7z a ../geo.7z '-ir!geo/*.mrs' '-x!geo/private/'

# Read include and exclude patterns from UTF-8 text files.
gozstd7z a ../release.7z -r '@include.txt' '-x@exclude.txt'
```

| Switch | Effect |
| --- | --- |
| `-r`, `-r-`, `-r0` | Search recursively, disable recursive search (default), or recurse only for wildcard patterns. |
| `-i!pattern`, `-x!pattern` | Include or exclude matching paths. Exclusions take precedence. |
| `@file`, `-i@file`, `-x@file` | Read one pattern per line. Paths are relative to the working directory. Blank lines are ignored. |
| `-ssc`, `-ssc-` | Match case sensitively or insensitively. The default is case insensitive on Windows and case sensitive elsewhere. |
| `-spd` | Treat wildcard characters literally. |
| `--` | Stop parsing switches and list files. |

If you supply only exclusions, `gozstd7z` includes everything else under
the current directory. Excluding a directory skips its entire subtree.

`*` matches zero or more characters and `?` matches one character. Neither
crosses a path separator. Brackets are literal. A leading directory anchors
the search, so `-ir!geo/*.mrs` matches `geo/sub/a.mrs` but skips `other/geo/a.mrs`.
Selecting a directory includes its subtree even with `-r-`. A trailing slash
restricts a pattern to directories.

Use `r`, `r-`, or `r0` after `-i` or `-x` to override recursion for one rule.
Likewise, `w` enables wildcards and `w-` disables them for that rule. For example,
`-xrw-!a?.txt` excludes files literally named `a?.txt` at any depth.

## License

[BSD 3-Clause](LICENSE). When redistributing binaries, also include the
[fastcompress license](https://github.com/MetaCubeX/fastcompress/blob/main/LICENSE).
