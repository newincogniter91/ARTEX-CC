package store

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/SREsAreHumanToo/ARTEX-CC/tools"
)

const redactedPassword = "***"

var (
	urlPasswordParam = regexp.MustCompile(`([?&](?:ssl)?password=)[^&#]*`)
	// A backslash escapes the next character in both quoted and unquoted
	// values, so password=pa\ ss is one value. An unterminated quote runs to
	// the end: a malformed DSN must not show the rest of its secret.
	kvPassword = regexp.MustCompile(`(?i)(\b(?:ssl)?password\s*=\s*)('(?:\\.|[^'\\])*(?:'|\\?$)|(?:\\.|\\$|[^\s\\])+)`)
)

// RedactDSN masks the password and sslpassword in a PostgreSQL connection
// string, in either URL form (userinfo, ?password= or ?sslpassword=) or
// key=value form, keeping the rest intact.
func RedactDSN(dsn string) string {
	start, _ := tools.URLAuthority(dsn)
	if start < 0 {
		return kvPassword.ReplaceAllString(dsn, "${1}"+redactedPassword)
	}
	if stripped, userinfo, found := tools.SplitURLUserinfo(dsn); found {
		if user, _, hasPass := strings.Cut(userinfo, ":"); hasPass {
			dsn = stripped[:start] + user + ":" + redactedPassword + "@" + stripped[start:]
		}
	}
	return urlPasswordParam.ReplaceAllString(dsn, "${1}"+redactedPassword)
}

// DSNDatabase names the database a PostgreSQL connection string connects to,
// without the user or password.
func DSNDatabase(dsn string) string {
	if dsn == "" {
		return "default SQLite database"
	}
	if strings.Contains(dsn, "://") {
		if u, err := url.Parse(dsn); err != nil {
			return "unknown"
		} else if u.Host != "" {
			dbName := strings.TrimPrefix(u.Path, "/")
			if dbName == "" {
				dbName = "unknown"
			}
			port := u.Port()
			if port != "" {
				if _, err := strconv.Atoi(port); err != nil {
					return "unknown"
				}
			} else if strings.Contains(u.Host, ":") {
				return "unknown"
			} else {
				port = "5432"
			}
			return fmt.Sprintf("%s on %s", dbName, net.JoinHostPort(u.Hostname(), port))
		}
	}
	if strings.Contains(dsn, "dbname=") {
		fields := strings.Fields(dsn)
		var dbName, host, port string
		for _, field := range fields {
			if k, v, ok := strings.Cut(field, "="); ok {
				switch k {
				case "dbname":
					dbName = v
				case "host":
					host = v
				case "port":
					port = v
				}
			}
		}
		if dbName != "" {
			if port == "" {
				port = "5432"
			}
			return fmt.Sprintf("%s on %s", dbName, net.JoinHostPort(host, port))
		}
	}
	return dsn
}

// DSNEndpoints lists the host:port of every server a PostgreSQL connection
// string names, fallbacks included, leaving out Unix sockets.
func DSNEndpoints(dsn string) ([]string, error) {
	if u, err := url.Parse(dsn); err == nil && u.Host != "" {
		var out []string
		for _, hostPort := range strings.Split(u.Host, ",") {
			host, port, err := net.SplitHostPort(hostPort)
			if err != nil {
				host = hostPort
				port = u.Port()
			}
			if port == "" {
				port = "5432"
			}
			out = append(out, net.JoinHostPort(host, port))
		}
		return out, nil
	}
	if strings.Contains(dsn, "host=") {
		fields := strings.Fields(dsn)
		var host, port string
		for _, field := range fields {
			if k, v, ok := strings.Cut(field, "="); ok {
				if k == "host" {
					host = v
				}
				if k == "port" {
					port = v
				}
			}
		}
		if host == "" {
			return nil, nil
		}
		if strings.HasPrefix(host, "/") {
			return nil, nil
		}
		if port == "" {
			port = "5432"
		}
		return []string{net.JoinHostPort(host, port)}, nil
	}
	return nil, nil
}
