package protocol

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxModules bounds how many modules a peer's listing may hold: no daemon serves more than a few hundred, and each is kept with a name and comment of up to a line apiece.
const maxModules = 4096

// ReadModuleList reads the daemon's answer to a "#list" request.  Lines which are not tab-separated, such as a message of the day, are skipped, though upstream cannot tell a tab-separated one from a module and neither can this.  From proto 25 on the listing ends with "@RSYNCD: EXIT"; below that the daemon just closes the connection.
func ReadModuleList(r io.Reader, version int) ([]ModuleInfo, error) {
	var modules []ModuleInfo
	for range maxHandshakeLines {
		line, err := readLine(r)
		if errors.Is(err, io.EOF) {
			if version < 25 {
				return modules, nil
			}
			return nil, fmt.Errorf("module list cut short: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return nil, fmt.Errorf("read module list: %w", err)
		}
		if strings.HasPrefix(line, "@RSYNCD: EXIT") {
			return modules, nil
		}
		if err := ParseError(line); err != nil {
			return nil, err
		}
		if name, comment, ok := strings.Cut(line, "\t"); ok {
			if len(modules) >= maxModules {
				return nil, errors.New("module list too long")
			}
			modules = append(modules, ModuleInfo{Name: strings.TrimRight(name, " "), Comment: comment})
		}
	}
	return nil, errors.New("module list has too many lines")
}
