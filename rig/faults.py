"""faults.py <tree>: puts the hooks of the rig's broken builds into a checkout that is thrown away. -X main.rigFault=<kind> picks one."""
import os, sys
os.chdir(sys.argv[1])
def sub(path, old, new):
    text = open(path).read(); assert text.count(old) == 1, (path, old, text.count(old)); open(path, 'w').write(text.replace(old, new))
open('cmd/subrouter/rigfault.go', 'w').write('''package main

import (
	"errors"
	"os"
	"time"

	"github.com/discordwell/subrouter/internal/proxy"
)

var rigFault string

func init() {
	proxy.RigNoAccounts = rigFault == "fewer"
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		switch rigFault {
		case "dead":
			os.Exit(3)
		case "hangs":
			time.Sleep(time.Hour)
		case "slow":
			time.Sleep(4 * time.Second)
		}
	}
}

func rigFlags() error {
	if rigFault == "noflag" {
		return errors.New("flag provided but not defined: -worker-stop-grace")
	}
	return nil
}
''')
sub('cmd/subrouter/supervisor.go', '	if err := flags.Parse(args); err != nil {\n		return supervisorConfig{}, err\n	}\n', '	if err := errors.Join(rigFlags(), flags.Parse(args)); err != nil {\n		return supervisorConfig{}, err\n	}\n')
sub('internal/proxy/provider_accounts.go', 'func (s Server) accountListContext(ctx context.Context) []accounts.Account {\n', 'var RigNoAccounts bool\n\nfunc (s Server) accountListContext(ctx context.Context) []accounts.Account {\n	if RigNoAccounts {\n		return nil\n	}\n')
