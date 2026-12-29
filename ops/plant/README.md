# plant: which test is needed

It puts some 76,000 small mistakes into a copy of the program, one switch for each, and looks who notices when one is on: every Go test by itself, every story of the net (`internal/edge`) and one world of each kind. A test that sees nothing which the net or another test does not see too is needless, as far as these mistakes tell.

    cd ops
    go run ./plant -out ~/plant -package internal/relay                              # plays until every fault there was played
    go run ./plant -out ~/plant -package internal/proxy,cmd/subrouter -minutes 120   # stops earlier. The same command goes on
    go run ./plant -out ~/plant -package internal/proxy -part 3/8                    # one of eight machines
    go run ./plant -out ~/plant -answer                                              # weighs again what lies in the folder
    go run ./plant -out ~/plant -answer -without cut.txt                             # what nobody sees any more when these tests go
    go run ./plant -out ~/plant -show FAULT                                          # one fault as a patch, for EDGE_FAULT or patch -p1

For several machines, play one until it says that each test has run with nothing planted, copy its `controls-1of8.jsonl` into the folder of each, and at the end all `rounds-*.jsonl` into one folder for `-answer`. It needs Linux and `kernel.apparmor_restrict_unprivileged_userns=0`, as the net does. Each run sits in a box with a network and a `/tmp` of its own and a disk that it can only read, so no fault reaches a login or a provider.

| File | One line for |
|---|---|
| `tests.tsv` | each test: its lines and seconds, the faults that it sees and sees alone, who covers it, its mark, the verdict |
| `files.tsv` | each test file: the lines of its needless tests, and of the helpers that go with them |
| `faults.tsv`, `seen.tsv` | each fault and who sees it, and each pair of a fault and a test |
| `functions.tsv` | each function, those with the most faults that nobody sees first: there a story is missing |
| `curve.tsv` | how many lines of tests keep how much of what only tests see |
| `trust.tsv` | how often a verdict was taken back when more faults were played |

**The faults.** A condition that never or always holds, half a condition, `<` for `<=`, plus for minus, a call, an assignment, a header or a lock left out, an error lost, an answer turned round, a number that decides something doubled. A quarter of the time goes evenly over all functions, and the rest to the faults that decide most: those that few tests meet and no story. Left out is what no user would notice: the words of the log and of a message, what only tidies up (a deferred `Close`, the end of a context), buffer sizes, permissions, the number of a status, and functions that only make text. A fault that changed nothing in any run (`<` for `<=`, and the two were never equal) is not played, and `faults.tsv` says so.

**Before you cut.** Read the mark: it says that the comment, the commit or `docs/design/promises.md` names a bug or a promise. Scripts, pages, texts, races and what only a Mac does are planted nowhere, so a test of those looks needless and is not.
