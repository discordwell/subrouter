# plant: which test is needed

It plants thousands of small mistakes in a copy of the program and looks who notices each: every Go test by itself, every story of the net (`internal/edge`) and one world of each kind. A test that sees nothing which the net or another test does not see too is needless, as far as these mistakes tell.

    cd ops && go run ./plant -package internal/relay -out ~/plant/relay                  # plays until every fault was played
    cd ops && go run ./plant -package internal/proxy -out ~/plant/proxy -minutes 120     # stops earlier. The same command goes on
    cd ops && go run ./plant -package internal/proxy -out ~/plant/proxy -part 3/8        # one of eight machines. Copy the controls-*.jsonl and
    cd ops && go run ./plant -package internal/proxy -out ~/plant/proxy -answer          # rounds-*.jsonl of all into one folder, and weigh them
    cd ops && go run ./plant -package internal/relay -out ~/plant/relay -show FAULT      # one fault as a patch, for EDGE_FAULT or patch -p1

It needs Linux and `kernel.apparmor_restrict_unprivileged_userns=0`, as the net does. Each run sits in a box with a network of its own, a `/tmp` of its own and a disk that it can only read, so no fault reaches a login or a provider.

| File | One line for |
|---|---|
| `tests.tsv` | each test: its lines and seconds, the faults that it sees and sees alone, who covers it, its mark, the verdict |
| `files.tsv` | each test file: the lines of its needless tests, and of helpers that go with them |
| `faults.tsv`, `seen.tsv` | each fault and who sees it, and each pair of a fault and a test |
| `functions.tsv` | each function, those with the most faults that nobody sees first: there a story is missing |
| `trust.tsv` | how often a verdict was taken back when more faults were played |

**The faults.** A condition that never or always holds, half a condition, `<` for `<=`, plus for minus, a call, an assignment, a header or a lock left out, an error lost, an answer turned round, a number that decides something doubled. Each function gets one before any gets a second. Left out is what no user would notice: the words of the log and of a message, what only tidies up (a deferred `Close`, the end of a context), buffer sizes, permissions, the number of a status, and functions that only make text. A fault at a place where it changed nothing in any run (`<` for `<=`, and the two were never equal) is not played, and `faults.tsv` says so.

**Before you cut.** `needless` counts only for a test that met at least 20 faults (`-least`). A mark says that the comment, the commit or `docs/design/promises.md` names a bug or a promise: read it first. Scripts, pages, texts, races and the Mac's own files are planted nowhere, so a test of those looks needless, or `far away`, and is not.
