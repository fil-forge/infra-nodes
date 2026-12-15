package node

import (
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// --- Rendering ---------------------------------------------------------------

var libTemplateName = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// RenderTemplate is render_template: substitute ${NAME} in a template from
// the environment, writing the result into the secrets tmpfs at 0400 root.
// It reports whether the destination changed, so the caller can restart only
// what changed.
//
// Only the exact form ${NAME} is replaced; a bare $ is left alone, and a name
// with no value in the environment is an error rather than an empty string,
// because an empty password renders a config that starts and then fails
// somewhere far away. lib.sh did this in Python, never with an eval'd heredoc
// that would let a `$(...)` inside a secret run as root; this is the same
// substitution, including Python's reading the template in text mode, which
// turns \r\n and a lone \r into \n.
func (n *Node) RenderTemplate(template, destination string) bool {
	data, err := n.Files.Read(template)
	if err != nil {
		n.Die("no template at %s", template)
	}
	n.libRequireSecretsDir(".render")
	rendered, ok := n.libRenderText(data)
	if !ok {
		n.Die("rendering %s failed", template)
	}
	return n.libReplaceSecret(destination, []byte(rendered))
}

// renderText is render_template's Python program: the substitution, or the
// complaint it exits with.
func (n *Node) libRenderText(data []byte) (string, bool) {
	if !utf8.Valid(data) {
		n.Warn("UnicodeDecodeError: 'utf-8' codec can't decode the template")
		return "", false
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	missing := map[string]bool{}
	invalid := false
	rendered := libTemplateName.ReplaceAllStringFunc(text, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := n.Env.Lookup(name)
		if !ok {
			missing[name] = true
			return ""
		}
		if !utf8.ValidString(v) {
			invalid = true
		}
		return v
	})
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for k := range missing {
			names = append(names, k)
		}
		sort.Strings(names)
		n.Warn("unset in the environment: %s", strings.Join(names, ", "))
		return "", false
	}
	if invalid {
		// Python takes a value that is not UTF-8 in with surrogateescape and
		// cannot write it back out as UTF-8.
		n.Warn("UnicodeEncodeError: 'utf-8' codec can't encode a value: surrogates not allowed")
		return "", false
	}
	return rendered, true
}

// requireSecretsDir stands for the mktemp in the secrets directory that
// lib.sh's writers start with, which fails when the tmpfs is not there.
func (n *Node) libRequireSecretsDir(prefix string) {
	if !n.Files.IsDir(SecretsDir) {
		n.Warn("mktemp: failed to create file via template '%s/%s.XXXXXX': No such file or directory", SecretsDir, prefix)
		n.Die("mktemp failed in %s", SecretsDir)
	}
}

// replaceSecret writes data to destination at 0400 unless destination is a
// file that already holds it, and reports whether it wrote. Through a file
// created at 0400 next to the destination and renamed over it, as lib.sh's
// mktemp, chmod and mv did through the tmpfs.
func (n *Node) libReplaceSecret(destination string, data []byte) bool {
	if n.Files.IsFile(destination) && n.Files.Same(destination, data) {
		return false
	}
	if err := n.Files.WriteAtomic(destination, data, 0o400); err != nil {
		n.Die("could not write %s", destination)
	}
	return true
}

// WriteSecretFile is write_secret_file: write a literal secret into the
// tmpfs, with the same 0400 and the same changed/unchanged answer as
// RenderTemplate.
func (n *Node) WriteSecretFile(destination, content string) bool {
	n.libRequireSecretsDir(".write")
	return n.libReplaceSecret(destination, []byte(content))
}

// PiriWalletHex is piri_wallet_hex. Piri's --wallet-file is not a private
// key. It is a hex-encoded Filecoin keystore record,
// {"Type":"delegated","PrivateKey":"<base64 raw key>"}, hex again on the
// outside: piri reads the file, hex-decodes it and unmarshals the JSON.
// OpenBao holds the bare key, so the wrapping happens here. The key never
// reaches a command line: lib.sh piped it into Python, and this needs no
// process at all.
//
// A key that is not hex stops the run with status 1, as the failed $(...)
// did under set -e.
func (n *Node) PiriWalletHex(rawKey string) string {
	out, err := libPiriWalletHex(rawKey)
	if err != "" {
		n.Warn("binascii.Error: %s", err)
		n.Exit(1)
	}
	return out
}

func libPiriWalletHex(rawKey string) (string, string) {
	key := libPyStrip(rawKey)
	for i := 0; i < len(key); i++ {
		if key[i] >= 0x80 {
			return "", "string argument should contain only ASCII characters"
		}
	}
	if len(key)%2 != 0 {
		return "", "Odd-length string"
	}
	raw, decodeErr := hex.DecodeString(key)
	if decodeErr != nil {
		return "", "Non-hexadecimal digit found"
	}
	record := `{"Type":"delegated","PrivateKey":"` + base64.StdEncoding.EncodeToString(raw) + `"}`
	return hex.EncodeToString([]byte(record)), ""
}
