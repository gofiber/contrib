package spnego

import (
	"errors"
	"os"
	"path"
	"testing"
	"time"

	"github.com/gofiber/contrib/v3/spnego/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

// writeMockKeytab writes a keytab holding a single principal and returns its path.
func writeMockKeytab(t *testing.T, dir, name, principal string) string {
	t.Helper()
	filename := path.Join(dir, name)
	_, clean, err := utils.NewMockKeytab(
		utils.WithPrincipal(principal),
		utils.WithRealm("TEST.LOCAL"),
		utils.WithFilename(filename),
		utils.WithPairs(utils.EncryptTypePair{
			Version:     2,
			EncryptType: 18,
			CreateTime:  time.Now(),
		}),
	)
	require.NoError(t, err)
	t.Cleanup(clean)
	return filename
}

func TestKeytabFileLookupCaching(t *testing.T) {
	t.Run("reuses the merged keytab while the files are unchanged", func(t *testing.T) {
		filename := writeMockKeytab(t, t.TempDir(), "sso.keytab", "HTTP/sso.example.com")
		fn, err := NewKeytabFileLookupFunc(filename)
		require.NoError(t, err)

		first, err := fn()
		require.NoError(t, err)
		second, err := fn()
		require.NoError(t, err)

		// A stable pointer means the keytab was not re-read, and derived values stay valid.
		require.Same(t, first, second)
	})

	t.Run("reloads after the keytab changes on disk", func(t *testing.T) {
		dir := t.TempDir()
		filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
		fn, err := NewKeytabFileLookupFunc(filename)
		require.NoError(t, err)

		before, err := fn()
		require.NoError(t, err)
		require.Len(t, utils.GetKeytabInfo(before), 1)

		// Rotate in place with a different principal; the helper truncates, so the stamp moves.
		replacement := writeMockKeytab(t, dir, "rotated.keytab", "HTTP/rotated.example.com")
		contents, err := os.ReadFile(replacement)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filename, contents, 0o600))
		require.NoError(t, os.Chtimes(filename, time.Now().Add(time.Second), time.Now().Add(time.Second)))

		after, err := fn()
		require.NoError(t, err)
		require.NotSame(t, before, after)

		info := utils.GetKeytabInfo(after)
		require.Len(t, info, 1)
		require.Equal(t, "HTTP/rotated.example.com@TEST.LOCAL", info[0].PrincipalName)
	})

	t.Run("reports a missing keytab file", func(t *testing.T) {
		fn, err := NewKeytabFileLookupFunc(path.Join(t.TempDir(), "absent.keytab"))
		require.NoError(t, err)
		_, err = fn()
		require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
	})
}

// Removing a keytab revokes its keys, and a replacement that is still being written does not
// bring them back.
func TestKeysOfARemovedKeytabStayRevoked(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	content, err := kdc.keytab.Marshal()
	require.NoError(t, err)
	for name, revoke := range map[string]func(t *testing.T, filename, another string){
		"removed":    func(t *testing.T, filename, _ string) { require.NoError(t, os.Remove(filename)) },
		"unreadable": func(t *testing.T, filename, _ string) { makeUnreadable(t, filename) },
		"removed while another changes": func(t *testing.T, filename, another string) {
			require.NoError(t, errors.Join(os.Remove(filename), os.Chtimes(another, time.Time{}, time.Now().Add(time.Hour))))
		},
	} {
		t.Run(name, func(t *testing.T) {
			another := writeMockKeytab(t, t.TempDir(), "another.keytab", "HTTP/another.example.com")
			filename := path.Join(t.TempDir(), "sso.keytab")
			require.NoError(t, os.WriteFile(filename, content, 0o600))
			lookup, err := NewKeytabFileLookupFunc(another, filename)
			require.NoError(t, err)
			send := protectedApp(t, Config{KeytabLookup: lookup})
			requireAccepted(t, send(kdc.forge(t).header), "alice@"+testRealm)

			revoke(t, filename, another)
			require.Equal(t, fiber.StatusInternalServerError, send(kdc.forge(t).header).Response.StatusCode())
			require.NoError(t, os.RemoveAll(filename))
			require.NoError(t, os.WriteFile(filename, nil, 0o600))
			require.Equal(t, fiber.StatusInternalServerError, send(kdc.forge(t).header).Response.StatusCode())
			require.NoError(t, os.WriteFile(filename, content, 0o600))
			requireAccepted(t, send(kdc.forge(t).header), "alice@"+testRealm)
		})
	}
}

func TestNewSystemKeytabLookupFunc(t *testing.T) {
	t.Run("loads the keytab named by KRB5_KTNAME", func(t *testing.T) {
		filename := writeMockKeytab(t, t.TempDir(), "system.keytab", "HTTP/system.example.com")
		t.Setenv("KRB5_KTNAME", filename)

		fn, err := NewSystemKeytabLookupFunc()
		require.NoError(t, err)
		kt, err := fn()
		require.NoError(t, err)

		info := utils.GetKeytabInfo(kt)
		require.Len(t, info, 1)
		require.Equal(t, "HTTP/system.example.com@TEST.LOCAL", info[0].PrincipalName)
	})

	t.Run("accepts the FILE: prefix MIT Kerberos allows", func(t *testing.T) {
		filename := writeMockKeytab(t, t.TempDir(), "system.keytab", "HTTP/system.example.com")
		t.Setenv("KRB5_KTNAME", "FILE:"+filename)

		fn, err := NewSystemKeytabLookupFunc()
		require.NoError(t, err)
		_, err = fn()
		require.NoError(t, err)
	})

	t.Run("accepts a lowercase file type", func(t *testing.T) {
		filename := writeMockKeytab(t, t.TempDir(), "system.keytab", "HTTP/system.example.com")
		t.Setenv("KRB5_KTNAME", "file:"+filename)

		fn, err := NewSystemKeytabLookupFunc()
		require.NoError(t, err)
		_, err = fn()
		require.NoError(t, err, "type names are case-insensitive")
	})

	t.Run("falls back to the default path when KRB5_KTNAME is unset", func(t *testing.T) {
		t.Setenv("KRB5_KTNAME", "")

		fn, err := NewSystemKeytabLookupFunc()
		require.NoError(t, err)
		require.NotNil(t, fn)

		// The path is not exposed, so it is observed through a load naming the file it tried.
		if _, statErr := os.Stat(DefaultSystemKeytabPath); statErr != nil {
			_, loadErr := fn()
			require.ErrorContains(t, loadErr, DefaultSystemKeytabPath,
				"an unset KRB5_KTNAME must resolve to DefaultSystemKeytabPath")
		}
	})

	t.Run("the default path is MIT Kerberos's standard location", func(t *testing.T) {
		// A literal: exported API, and moving it silently relocates every host using it.
		require.Equal(t, "/etc/krb5.keytab", DefaultSystemKeytabPath)
	})

	t.Run("accepts the WRFILE: prefix", func(t *testing.T) {
		filename := writeMockKeytab(t, t.TempDir(), "system.keytab", "HTTP/system.example.com")
		t.Setenv("KRB5_KTNAME", "WRFILE:"+filename)

		fn, err := NewSystemKeytabLookupFunc()
		require.NoError(t, err)
		_, err = fn()
		require.NoError(t, err)
	})

	t.Run("rejects keytab types that are not plain files", func(t *testing.T) {
		for _, name := range []string{
			"KEYRING:persistent:0:0",
			"MEMORY:mykeytab",
			"ANY:FILE:/tmp/a",
			"DIR:/etc/krb5kt",
			"SRVTAB:/etc/srvtab",
			"keyring:persistent:0:0", // type names are case-insensitive
		} {
			t.Setenv("KRB5_KTNAME", name)
			_, err := NewSystemKeytabLookupFunc()
			require.ErrorIs(t, err, ErrUnsupportedKeytabResidualType, name)
		}
	})

	t.Run("treats a path as a path, not a residual type", func(t *testing.T) {
		// resolveKeytabResidual never touches the filesystem, so nothing here need exist.
		for _, name := range []string{
			path.Join(t.TempDir(), "system.keytab"), // POSIX absolute path
			`C:\krb5.keytab`,                        // Windows drive letter
			`c:/krb5.keytab`,                        // lowercase, forward slashes
			`\\host\share\kt`,                       // UNC path
			"backup:2024.keytab",                    // relative name that happens to contain a colon
		} {
			resolved, err := resolveKeytabResidual(name)
			require.NoError(t, err, name)
			require.Equal(t, name, resolved, name)
		}
	})

	t.Run("rejects a file type with no residual", func(t *testing.T) {
		t.Setenv("KRB5_KTNAME", "FILE:")
		_, err := NewSystemKeytabLookupFunc()
		require.ErrorIs(t, err, ErrConfigInvalidOfAtLeastOneKeytabFileRequired)
	})
}
