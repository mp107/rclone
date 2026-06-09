package chomikuj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
)

const baseURL = "https://chomikuj.pl"

type chomikSession struct {
	jar      http.CookieJar
	username string
	token    string
}

var (
	errRequestFailed = errors.New("request failed")
	errTokenNotFound = errors.New("token not found")

	tokenRegex       = regexp.MustCompile(`__RequestVerificationToken(?:.*?)value=\"(.*?)\"`)
	defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0"
	formContentType  = "application/x-www-form-urlencoded"

	sessionMu sync.Mutex
	sessions  = make(map[string]*chomikSession)
)

// Fs implements fs.Fs
type Fs struct {
	name     string
	root     string
	opt      Options
	client   *http.Client
	username string
	token    string
	features *fs.Features
}

type Options struct {
	Username string `config:"username"`
	Password string `config:"password"`
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "chomikuj",
		Description: "Chomikuj.pl backend (nieoficjalny)",
		NewFs:       NewFs,
		Options: []fs.Option{
			{
				Name:     "username",
				Help:     "Chomikuj username (login)",
				Required: true,
			},
			{
				Name:     "password",
				Help:     "Chomikuj password",
				Required: true,
			},
		},
	})
}

func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := Options{}
	if err := configstruct.Set(m, &opt); err != nil {
		return nil, err
	}

	sessionKey := opt.Username + "\x00" + opt.Password

	sessionMu.Lock()
	sess, exists := sessions[sessionKey]
	if !exists {
		jar, err := cookiejar.New(nil)
		if err != nil {
			sessionMu.Unlock()
			return nil, fmt.Errorf("failed to create cookie jar: %w", err)
		}
		sess = &chomikSession{jar: jar}
		sessions[sessionKey] = sess
	}
	sessionMu.Unlock()

	f := &Fs{
		name: name,
		root: strings.Trim(root, "/"),
		opt:  opt,
		client: &http.Client{
			Timeout: 30 * time.Second,
			Jar:     sess.jar,
		},
	}

	f.features = (&fs.Features{
		CaseInsensitive:         false,
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)

	// Authenticate sequentially only if a shared active session does not already exist
	sessionMu.Lock()
	if sess.username == "" {
		if err := f.login(ctx); err != nil {
			sessionMu.Unlock()
			return nil, fmt.Errorf("login failed: %w", err)
		}
		sess.username = f.username
		sess.token = f.token
	} else {
		f.username = sess.username
		f.token = sess.token
	}
	sessionMu.Unlock()

	// Intercept path configurations to distinguish files from directory roots upfront
	if f.root != "" {
		_, err := f.resolveFolderId(ctx, f.root)
		if err != nil {
			// Root does not resolve to an active directory folder. Check parent contents.
			parts := strings.Split(f.root, "/")
			parentDir := ""
			leaf := f.root
			if len(parts) > 1 {
				parentDir = strings.Join(parts[:len(parts)-1], "/")
				leaf = parts[len(parts)-1]
			}

			tempFs := *f
			tempFs.root = ""
			entries, listErr := tempFs.List(ctx, parentDir)
			if listErr == nil {
				for _, entry := range entries {
					if obj, ok := entry.(*Object); ok {
						// Print descriptive logs for every parsed file inside the targeted folder layout
						fs.Debugf(f, "NewFs file check evaluated item: %q against target leaf: %q", obj.fileName, leaf)
						if obj.fileName == leaf {
							// Found a matching file layout entry! Re-anchor Fs to parent and signal ErrorIsFile
							f.root = parentDir
							return f, fs.ErrorIsFile
						}
					}
				}
			}
			// If it's neither an existing directory nor an existing file, it's a new directory path context.
			// Return f, nil so rclone can proceed to call Mkdir() or Put() on this route configuration.
			return f, nil
		}
	}

	return f, nil
}

func (f *Fs) Name() string   { return f.name }
func (f *Fs) Root() string   { return f.root }
func (f *Fs) String() string { return "Chomikuj backend for rclone" }

func (f *Fs) Precision() time.Duration { return time.Second }

func (f *Fs) Hashes() hash.Set { return hash.Set(0) }

func (f *Fs) Features() *fs.Features { return f.features }

// -------------------- listing --------------------
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	dir = strings.Trim(dir, "/")
	folderId := 0

	fullPath := strings.Trim(f.root, "/")
	if dir != "" {
		if fullPath != "" {
			fullPath += "/" + dir
		} else {
			fullPath = dir
		}
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	folderPath := "/" + url.PathEscape(username)
	if fullPath != "" {
		for _, segment := range strings.Split(fullPath, "/") {
			folderPath += "/" + url.PathEscape(segment)
		}
	}

	req, err := http.NewRequestWithContext(ctx, "GET", baseURL+folderPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	html := string(respBody)
	fs.Debugf(f, "GET %s -> status %d body len=%d", folderPath, resp.StatusCode, len(respBody))

	if tokenMatch := tokenRegex.FindSubmatch(respBody); len(tokenMatch) >= 2 {
		f.token = string(tokenMatch[1])
	}

	lower := strings.ToLower(html)
	if strings.Contains(lower, "folder nie istnieje") || strings.Contains(lower, "strona nie istnieje") || resp.StatusCode == 404 {
		return nil, fs.ErrorDirNotFound
	}

	return f.parseFolderHtml(ctx, dir, folderId, html)
}

func (f *Fs) parseFolderHtml(ctx context.Context, dir string, folderId int, html string) (fs.DirEntries, error) {
	entries := make(fs.DirEntries, 0, 32)

	reRemoveRecommendations := regexp.MustCompile(`(?s)<div[^>]*class=["'][^"']*recommend_(?:panel|content|text)[^"']*["'][^>]*>.*?</div>\s*</div>`)
	html = reRemoveRecommendations.ReplaceAllString(html, "")
	html = regexp.MustCompile(`(?s)<div id="acceptChomikujTerms[^>]*>.*?</div>`).ReplaceAllString(html, "")

	foldersListHtml := html
	if start := strings.Index(html, `id="foldersList"`); start != -1 {
		foldersListHtml = html[start:]
		if end := strings.Index(foldersListHtml, `</table>`); end != -1 {
			foldersListHtml = foldersListHtml[:end]
		}
	} else {
		foldersListHtml = ""
	}

	folderRe := regexp.MustCompile(`(?i)<a href="/[^"']+/([^"']+)" rel="(\d+)" title="([^"]+)"`)
	seenFolders := map[string]bool{}

	for _, m := range folderRe.FindAllStringSubmatch(foldersListHtml, -1) {
		id := strings.TrimSpace(m[2])
		name := strings.TrimSpace(htmlUnescape(m[3]))

		if id == "" || id == "0" || name == "" || seenFolders[id] {
			continue
		}
		seenFolders[id] = true

		dirRemote := name
		if dir != "" {
			dirRemote = dir + "/" + name
		}

		d := fs.NewDir(dirRemote, time.Time{})
		d.SetSize(0)
		entries = append(entries, d)
	}

	blocks := strings.Split(html, "fileItemContainer")
	seenFiles := map[string]bool{}

	idRe := regexp.MustCompile(`(?i)fileIdContainer["'\s]*rel=["'](\d+)["']`)
	nameRe := regexp.MustCompile(`(?i)class=["'][^"']*filename[^"']*["'][^>]*>[\s\S]*?<a[^>]*>([\s\S]*?)</a>`)
	sizeRe := regexp.MustCompile(`(?i)<li><span>([\d.,]+\s*[A-Za-z]+)</span></li>`)
	dateRe := regexp.MustCompile(`(?i)<span class=["']date["']>([^<]+)</span>`)
	stripTagsRe := regexp.MustCompile(`<[^>]+>`)

	for _, block := range blocks[1:] {
		if strings.Contains(block, "rel=recommended") {
			continue
		}

		idMatch := idRe.FindStringSubmatch(block)
		if len(idMatch) < 2 {
			continue
		}
		id := idMatch[1]

		if seenFiles[id] {
			continue
		}
		seenFiles[id] = true

		name := ""
		if nameMatch := nameRe.FindStringSubmatch(block); len(nameMatch) >= 2 {
			cleanName := stripTagsRe.ReplaceAllString(nameMatch[1], "")
			name = strings.TrimSpace(htmlUnescape(cleanName))
		}

		if name == "" {
			continue
		}

		size := int64(0)
		if sizeMatch := sizeRe.FindStringSubmatch(block); len(sizeMatch) >= 2 {
			if b, err := parseSize(strings.TrimSpace(sizeMatch[1])); err == nil {
				size = b
			}
		}

		date := time.Time{}
		if dateMatch := dateRe.FindStringSubmatch(block); len(dateMatch) >= 2 {
			if t, err := tryParseDate(strings.TrimSpace(dateMatch[1])); err == nil {
				date = t
			}
		}

		remote := name
		if dir != "" {
			remote = dir + "/" + name
		}

		obj := &Object{
			fsys:     f,
			remote:   remote,
			size:     size,
			fileId:   mustAtoi(id),
			modTime:  date,
			fileName: name,
		}
		entries = append(entries, obj)
	}

	return entries, nil
}

func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	s = strings.ReplaceAll(s, ",", ".")
	parts := strings.Fields(s)
	if len(parts) == 0 {
		return 0, fmt.Errorf("invalid size")
	}
	if len(parts) == 1 {
		val := parts[0]
		re := regexp.MustCompile(`^([\d.]+)\s*([KMGT]?B)?$`)
		m := re.FindStringSubmatch(val)
		if len(m) >= 2 {
			numStr := m[1]
			unit := ""
			if len(m) >= 3 {
				unit = m[2]
			}
			f, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return 0, err
			}
			switch unit {
			case "KB":
				return int64(f * 1024), nil
			case "MB":
				return int64(f * 1024 * 1024), nil
			case "GB":
				return int64(f * 1024 * 1024 * 1024), nil
			case "TB":
				return int64(f * 1024 * 1024 * 1024 * 1024), nil
			default:
				return int64(f), nil
			}
		}
		return 0, fmt.Errorf("unknown size format")
	}
	numStr := parts[0]
	unit := parts[1]
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, err
	}
	switch unit {
	case "B", "BYTES":
		return int64(f), nil
	case "KB", "K":
		return int64(f * 1024), nil
	case "MB", "M":
		return int64(f * 1024 * 1024), nil
	case "GB", "G":
		return int64(f * 1024 * 1024 * 1024), nil
	case "TB", "T":
		return int64(f * 1024 * 1024 * 1024 * 1024), nil
	default:
		return int64(f), nil
	}
}

func tryParseDate(s string) (time.Time, error) {
	formats := []string{
		"2006-01-02 15:04",
		"02-01-2006 15:04",
		"02 Jan 2006 15:04",
		"02.01.2006 15:04",
		time.RFC3339,
	}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparsed date")
}

func htmlUnescape(s string) string {
	replacer := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#39;", "'",
	)
	return replacer.Replace(s)
}

func mustAtoi(s string) int {
	i, _ := strconv.Atoi(s)
	return i
}

// -------------------- NewObject --------------------
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	originalRemote := remote
	cleanRemote := strings.Trim(remote, "/")

	// Unify f.root and remote to form an absolute path sequence from the account base context
	fullPath := strings.Trim(f.root, "/")
	if cleanRemote != "" {
		if fullPath != "" {
			fullPath += "/" + cleanRemote
		} else {
			fullPath = cleanRemote
		}
	}

	if fullPath == "" {
		return nil, fs.ErrorObjectNotFound
	}

	// Break down the constructed absolute trajectory into its explicit parent directory path and terminal file name
	parts := strings.Split(fullPath, "/")
	dir := ""
	filename := fullPath
	if len(parts) > 1 {
		dir = strings.Join(parts[:len(parts)-1], "/")
		filename = parts[len(parts)-1]
	}

	// Instantiate an unrooted clone copy of the operational Fs layer to pull clean parent layouts safely
	tempFs := *f
	tempFs.root = ""
	entries, err := tempFs.List(ctx, dir)
	if err != nil {
		if errors.Is(err, fs.ErrorDirNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}

	// Track down the corresponding entity within the fetched hierarchy contents
	for _, entry := range entries {
		if obj, ok := entry.(*Object); ok {
			if obj.fileName == filename {
				obj.fsys = f
				obj.remote = originalRemote
				return obj, nil
			}
		}
	}

	return nil, fs.ErrorObjectNotFound
}

// -------------------- Put (upload) --------------------
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	fullPath := strings.Trim(f.root, "/")
	remotePath := src.Remote()

	elements := strings.Split(remotePath, "/")
	fileName := elements[len(elements)-1]

	if fullPath == remotePath {
		fullPath = ""
	} else if strings.HasSuffix(fullPath, "/"+remotePath) {
		fullPath = strings.TrimSuffix(fullPath, "/"+remotePath)
	} else {
		if len(elements) > 1 {
			remoteDir := strings.Join(elements[:len(elements)-1], "/")
			if fullPath != "" {
				fullPath += "/" + remoteDir
			} else {
				fullPath = remoteDir
			}
		}
	}

	folderId, err := f.resolveFolderId(ctx, fullPath)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	respBody, err := f.postFormWithToken(ctx, "/action/Upload/GetUrl", map[string]string{
		"accountname": username,
		"folderid":    strconv.Itoa(folderId),
	})
	if err != nil {
		return nil, err
	}

	var j struct {
		Url string `json:"Url"`
	}
	if err := json.Unmarshal(respBody, &j); err != nil || j.Url == "" {
		return nil, errRequestFailed
	}

	tmpFile, err := os.CreateTemp("", "rclone-chomikuj-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmpFile.Name())
	if _, err := io.Copy(tmpFile, in); err != nil {
		tmpFile.Close()
		return nil, err
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		tmpFile.Close()
		return nil, err
	}
	tmpFile.Close()

	fakeSrc := &localObjectInfo{
		remote: fileName,
		path:   tmpFile.Name(),
		size:   src.Size(),
		mod:    src.ModTime(ctx),
	}

	uploadResp, err := f.multipartUpload(ctx, j.Url, "files[]", fakeSrc)
	if err != nil {
		return nil, err
	}

	var uploadResponse struct {
		Files []struct {
			FileId int64 `json:"fileId"`
		} `json:"files"`
	}

	if err := json.Unmarshal(uploadResp, &uploadResponse); err == nil && len(uploadResponse.Files) > 0 {
		obj := &Object{
			fsys:     f,
			remote:   src.Remote(),
			fileId:   int(uploadResponse.Files[0].FileId),
			size:     src.Size(),
			modTime:  src.ModTime(ctx),
			fileName: fileName,
		}
		return obj, nil
	}

	return nil, fmt.Errorf("upload completed but backend failed to parse structural envelope verification payload")
}

// Move renames an object within the same directory context or moves it to a new directory
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	chomikObj, ok := src.(*Object)
	if !ok {
		return nil, fs.ErrorCantMove
	}

	srcFs, ok := src.Fs().(*Fs)
	if !ok {
		return nil, fs.ErrorCantMove
	}

	// Harmonize roots and file parameters into deterministic absolute system trajectory paths
	srcFullPath := strings.Trim(srcFs.root, "/")
	srcRemote := strings.Trim(src.Remote(), "/")
	if srcFullPath == srcRemote || strings.HasSuffix(srcFullPath, "/"+srcRemote) {
		// keep as is
	} else if srcRemote != "" {
		if srcFullPath != "" {
			srcFullPath += "/" + srcRemote
		} else {
			srcFullPath = srcRemote
		}
	}

	dstFullPath := strings.Trim(f.root, "/")
	dstRemote := strings.Trim(remote, "/")
	if dstFullPath == dstRemote || strings.HasSuffix(dstFullPath, "/"+dstRemote) {
		// keep as is
	} else if dstRemote != "" {
		if dstFullPath != "" {
			dstFullPath += "/" + dstRemote
		} else {
			dstFullPath = dstRemote
		}
	}

	srcParts := strings.Split(srcFullPath, "/")
	srcDir := ""
	srcName := srcFullPath
	if len(srcParts) > 1 {
		srcDir = strings.Join(srcParts[:len(srcParts)-1], "/")
		srcName = srcParts[len(srcParts)-1]
	}

	dstParts := strings.Split(dstFullPath, "/")
	dstDir := ""
	dstName := dstFullPath
	if len(dstParts) > 1 {
		dstDir = strings.Join(dstParts[:len(dstParts)-1], "/")
		dstName = dstParts[len(dstParts)-1]
	}

	// Resolve actual parent IDs across shared destinations context safely
	srcFolderId, err := f.resolveFolderId(ctx, srcDir)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	dstFolderId, err := f.resolveFolderId(ctx, dstDir)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	// Ensure our active authentication validation token context is loaded
	if f.token == "" {
		if t, err := f.fetchToken(ctx); err == nil {
			f.token = t
		} else {
			return nil, err
		}
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	// 1. Handle server-side directory migration if parents don't match
	if srcFolderId != dstFolderId {
		valsMove := url.Values{}
		valsMove.Set("ChomikName", username)
		valsMove.Set("FolderId", strconv.Itoa(srcFolderId))
		valsMove.Set("FileId", strconv.Itoa(chomikObj.fileId))
		valsMove.Set("FolderTo", strconv.Itoa(dstFolderId))
		valsMove.Set("__RequestVerificationToken", f.token)

		reqMove, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FileDetails/MoveFileAction", strings.NewReader(valsMove.Encode()))
		if err != nil {
			return nil, err
		}
		reqMove.Header.Set("Content-Type", formContentType)
		reqMove.Header.Set("User-Agent", defaultUserAgent)
		reqMove.Header.Set("X-Requested-With", "XMLHttpRequest")
		reqMove.Header.Set("Origin", baseURL)

		refererURL := baseURL + "/" + url.PathEscape(username)
		if srcDir != "" {
			for _, segment := range strings.Split(srcDir, "/") {
				if segment != "" {
					refererURL += "/" + url.PathEscape(segment)
				}
			}
		}
		reqMove.Header.Set("Referer", refererURL)

		respMove, err := f.client.Do(reqMove)
		if err != nil {
			return nil, err
		}
		respMoveBody, err := io.ReadAll(respMove.Body)
		respMove.Body.Close()
		if err != nil {
			return nil, err
		}

		fs.Debugf(f, "POST /action/FileDetails/MoveFileAction -> status %d body len=%d", respMove.StatusCode, len(respMoveBody))
		if respMove.StatusCode != 200 {
			return nil, fmt.Errorf("server-side file move across folders failed with status: %d", respMove.StatusCode)
		}
	}

	// 2. Handle file renaming step if target filename differs
	if srcName != dstName {
		nameToPost := dstName
		if dotIdx := strings.LastIndex(dstName, "."); dotIdx != -1 {
			nameToPost = dstName[:dotIdx]
		}

		valsRename := url.Values{}
		valsRename.Set("FileId", strconv.Itoa(chomikObj.fileId))
		valsRename.Set("Name", nameToPost)
		valsRename.Set("Description", "")
		valsRename.Set("__RequestVerificationToken", f.token)

		reqRename, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FileDetails/EditNameAndDescAction", strings.NewReader(valsRename.Encode()))
		if err != nil {
			return nil, err
		}
		reqRename.Header.Set("Content-Type", formContentType)
		reqRename.Header.Set("User-Agent", defaultUserAgent)
		reqRename.Header.Set("X-Requested-With", "XMLHttpRequest")
		reqRename.Header.Set("Origin", baseURL)

		refererURL := baseURL + "/" + url.PathEscape(username)
		if dstDir != "" {
			for _, segment := range strings.Split(dstDir, "/") {
				if segment != "" {
					refererURL += "/" + url.PathEscape(segment)
				}
			}
		}
		reqRename.Header.Set("Referer", refererURL)

		respRename, err := f.client.Do(reqRename)
		if err != nil {
			return nil, err
		}
		respRenameBody, err := io.ReadAll(respRename.Body)
		respRename.Body.Close()
		if err != nil {
			return nil, err
		}

		fs.Debugf(f, "POST /action/FileDetails/EditNameAndDescAction -> status %d body len=%d", respRename.StatusCode, len(respRenameBody))
		if respRename.StatusCode != 200 {
			return nil, fmt.Errorf("rename fallback failed with status code: %d", respRename.StatusCode)
		}
	}

	// Update object state metadata inside memory space safely
	chomikObj.remote = remote
	chomikObj.fileName = dstName

	return chomikObj, nil
}

// Copy copies an object server-side to a target destination trajectory context path
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	chomikObj, ok := src.(*Object)
	if !ok {
		return nil, fs.ErrorCantCopy
	}

	srcFs, ok := src.Fs().(*Fs)
	if !ok {
		return nil, fs.ErrorCantCopy
	}

	// Harmonize roots and file parameters into deterministic absolute system trajectory paths
	srcFullPath := strings.Trim(srcFs.root, "/")
	srcRemote := strings.Trim(src.Remote(), "/")
	if srcFullPath == srcRemote || strings.HasSuffix(srcFullPath, "/"+srcRemote) {
		// keep as is
	} else if srcRemote != "" {
		if srcFullPath != "" {
			srcFullPath += "/" + srcRemote
		} else {
			srcFullPath = srcRemote
		}
	}

	dstFullPath := strings.Trim(f.root, "/")
	dstRemote := strings.Trim(remote, "/")
	if dstFullPath == dstRemote || strings.HasSuffix(dstFullPath, "/"+dstRemote) {
		// keep as is
	} else if dstRemote != "" {
		if dstFullPath != "" {
			dstFullPath += "/" + dstRemote
		} else {
			dstFullPath = dstRemote
		}
	}

	srcParts := strings.Split(srcFullPath, "/")
	srcDir := ""
	srcName := srcFullPath
	if len(srcParts) > 1 {
		srcDir = strings.Join(srcParts[:len(srcParts)-1], "/")
		srcName = srcParts[len(srcParts)-1]
	}

	dstParts := strings.Split(dstFullPath, "/")
	dstDir := ""
	dstName := dstFullPath
	if len(dstParts) > 1 {
		dstDir = strings.Join(dstParts[:len(dstParts)-1], "/")
		dstName = dstParts[len(dstParts)-1]
	}

	// Resolve the matching internal folder ID indexes for tracking calls
	srcFolderId, err := f.resolveFolderId(ctx, srcDir)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	dstFolderId, err := f.resolveFolderId(ctx, dstDir)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	// Keep anti-forgery parsing context active and loaded
	if f.token == "" {
		if t, err := f.fetchToken(ctx); err == nil {
			f.token = t
		} else {
			return nil, err
		}
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	// Build form structures explicitly matching the trace specifications
	vals := url.Values{}
	vals.Set("ChomikName", username)
	vals.Set("FolderId", strconv.Itoa(srcFolderId))
	vals.Set("FileId", strconv.Itoa(chomikObj.fileId))
	vals.Set("FolderTo", strconv.Itoa(dstFolderId))
	vals.Set("__RequestVerificationToken", f.token)

	req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FileDetails/CopyFileAction", strings.NewReader(vals.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", formContentType)
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", baseURL)

	refererURL := baseURL + "/" + url.PathEscape(username)
	if srcDir != "" {
		for _, segment := range strings.Split(srcDir, "/") {
			if segment != "" {
				refererURL += "/" + url.PathEscape(segment)
			}
		}
	}
	req.Header.Set("Referer", refererURL)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	respBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}

	fs.Debugf(f, "POST /action/FileDetails/CopyFileAction -> status %d body len=%d", resp.StatusCode, len(respBody))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("server-side file duplication check rejected with status: %d", resp.StatusCode)
	}

	// Search the destination parent folder workspace to capture the new unique FileId context wrapper
	tempFs := *f
	tempFs.root = ""
	entries, err := tempFs.List(ctx, dstDir)
	if err != nil {
		return nil, err
	}

	// Try to extract the newly spawned tracking file identifier directly from the server's payload response
	var serverResponse struct {
		Id        int  `json:"Id"`
		FileId    int  `json:"FileId"`
		IsSuccess bool `json:"IsSuccess"`
	}
	_ = json.Unmarshal(respBody, &serverResponse)

	targetId := serverResponse.Id
	if targetId == 0 {
		targetId = serverResponse.FileId
	}

	var copiedObj *Object

	// Strategy 1: Match by direct File ID tracking sequence if provided
	if targetId != 0 {
		for _, entry := range entries {
			if obj, ok := entry.(*Object); ok {
				if obj.fileId == targetId {
					copiedObj = obj
					break
				}
			}
		}
	}

	// Strategy 2: Heuristic fallback context loop matching
	if copiedObj == nil {
		for _, entry := range entries {
			if obj, ok := entry.(*Object); ok {
				if srcFolderId != dstFolderId {
					// Different folders: name must align completely with original terminal identity
					if obj.fileName == srcName {
						copiedObj = obj
						break
					}
				} else {
					// Same folder copy: ensure we completely bypass the original active file identity
					if obj.fileId != chomikObj.fileId {
						ext := ""
						base := srcName
						if dotIdx := strings.LastIndex(srcName, "."); dotIdx != -1 {
							base = srcName[:dotIdx]
							ext = srcName[dotIdx:]
						}
						// Match if it shares the common base structure prefix and tail extensions layout safely
						if strings.HasPrefix(obj.fileName, base) && strings.HasSuffix(obj.fileName, ext) {
							// In case of multiple historic suffix targets, choose the newest one (highest ID sequence)
							if copiedObj == nil || obj.fileId > copiedObj.fileId {
								copiedObj = obj
							}
						}
					}
				}
			}
		}
	}

	if copiedObj == nil {
		return nil, fmt.Errorf("file copy executed successfully but system failed to look up the newly spawned index entry layer")
	}

	// Trigger trailing structural modification steps if target mapping layout edits the terminal string filename
	if srcName != dstName {
		nameToPost := dstName
		if dotIdx := strings.LastIndex(dstName, "."); dotIdx != -1 {
			nameToPost = dstName[:dotIdx]
		}

		valsRename := url.Values{}
		valsRename.Set("FileId", strconv.Itoa(copiedObj.fileId))
		valsRename.Set("Name", nameToPost)
		valsRename.Set("Description", "")
		valsRename.Set("__RequestVerificationToken", f.token)

		reqRename, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FileDetails/EditNameAndDescAction", strings.NewReader(valsRename.Encode()))
		if err != nil {
			return nil, err
		}
		reqRename.Header.Set("Content-Type", formContentType)
		reqRename.Header.Set("User-Agent", defaultUserAgent)
		reqRename.Header.Set("X-Requested-With", "XMLHttpRequest")
		reqRename.Header.Set("Origin", baseURL)

		dstRefererURL := baseURL + "/" + url.PathEscape(username)
		if dstDir != "" {
			for _, segment := range strings.Split(dstDir, "/") {
				if segment != "" {
					dstRefererURL += "/" + url.PathEscape(segment)
				}
			}
		}
		reqRename.Header.Set("Referer", dstRefererURL)

		respRename, err := f.client.Do(reqRename)
		if err != nil {
			return nil, err
		}
		respRenameBody, err := io.ReadAll(respRename.Body)
		respRename.Body.Close()
		if err != nil {
			return nil, err
		}

		fs.Debugf(f, "POST /action/FileDetails/EditNameAndDescAction (chained copy rename step) -> status %d body len=%d", respRename.StatusCode, len(respRenameBody))
		if respRename.StatusCode != 200 {
			return nil, fmt.Errorf("trailing name alternation transaction returned unexpected status: %d", respRename.StatusCode)
		}

		copiedObj.fileName = dstName
	}

	copiedObj.fsys = f
	copiedObj.remote = remote

	return copiedObj, nil
}

// -------------------- Remove / Mkdir / Rmdir --------------------
func (f *Fs) Remove(ctx context.Context, remote string) error {
	cleanRemote := strings.Trim(remote, "/")

	// 1. Resolve the target file object instance to extract its corresponding absolute ID mapping context
	obj, err := f.NewObject(ctx, remote)
	if err != nil {
		return err
	}
	chomikObj, ok := obj.(*Object)
	if !ok {
		return fs.ErrorObjectNotFound
	}
	fileId := chomikObj.fileId

	// 2. Identify and evaluate the structural layout directory parameters for parent resolution tasks
	fileFullPath := strings.Trim(f.root, "/")
	if cleanRemote != "" {
		if fileFullPath != "" {
			fileFullPath += "/" + cleanRemote
		} else {
			fileFullPath = cleanRemote
		}
	}

	parentPath := ""
	if idx := strings.LastIndex(fileFullPath, "/"); idx != -1 {
		parentPath = fileFullPath[:idx]
	}

	folderId, err := f.resolveFolderId(ctx, parentPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	// 3. Make sure structural platform verification tokens are extracted and available
	if f.token == "" {
		if t, err := f.fetchToken(ctx); err == nil {
			f.token = t
		} else {
			return err
		}
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	// 4. Assemble standard payload variables structured matching your trace parameters explicitly
	vals := url.Values{}
	vals.Set("ChomikName", username)
	vals.Set("FolderId", strconv.Itoa(folderId))
	vals.Set("FileId", strconv.Itoa(fileId))
	vals.Set("FolderTo", "0")
	vals.Set("__RequestVerificationToken", f.token)

	req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FileDetails/DeleteFileAction", strings.NewReader(vals.Encode()))
	if err != nil {
		return err
	}

	// 5. Apply core request headers extracted directly from verified terminal traces
	req.Header.Set("Content-Type", formContentType)
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")

	refererURL := baseURL + "/" + url.PathEscape(username)
	if parentPath != "" {
		refererURL += "/" + parentPath
	}
	req.Header.Set("Referer", refererURL)
	req.Header.Set("Origin", baseURL)

	// 6. Transmit request transaction out over current connection layers
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	fs.Debugf(f, "POST /action/FileDetails/DeleteFileAction -> status %d body len=%d", resp.StatusCode, len(respBody))
	fs.Debugf(f, "POST response body: %s", string(respBody))

	// 7. Process standard server transaction validation frameworks safely
	var serverResponse struct {
		Type      string `json:"Type"`
		IsSuccess bool   `json:"IsSuccess"`
		Content   string `json:"Content"`
	}

	if err := json.Unmarshal(respBody, &serverResponse); err == nil {
		if serverResponse.IsSuccess || strings.Contains(serverResponse.Content, "usunięty") {
			fs.Debugf(f, "Successfully deleted file %s (ID: %d)", remote, fileId)
			return nil
		}
	}

	bodyStr := string(respBody)
	if strings.Contains(strings.ToLower(bodyStr), "not found") || strings.Contains(strings.ToLower(bodyStr), "nie znaleziono") {
		return fs.ErrorObjectNotFound
	}

	return fs.ErrorCantPurge
}

func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	fullPath := strings.Trim(f.root, "/")
	dir = strings.Trim(dir, "/")
	if dir != "" {
		if fullPath != "" {
			fullPath += "/" + dir
		} else {
			fullPath = dir
		}
	}

	if fullPath == "" {
		return nil
	}

	parentPath := ""
	folderName := fullPath
	if idx := strings.LastIndex(fullPath, "/"); idx != -1 {
		parentPath = fullPath[:idx]
		folderName = fullPath[idx+1:]
	}

	parentFolderId, err := f.resolveFolderId(ctx, parentPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	respBody, err := f.postFormWithToken(ctx, "/action/FolderOptions/NewFolderAction", map[string]string{
		"ChomikName":           username,
		"FolderName":           folderName,
		"FolderId":             strconv.Itoa(parentFolderId),
		"AdultContent":         "false",
		"Password":             "",
		"NewFolderSetPassword": "false",
	})
	if err != nil {
		return err
	}

	var serverResponse struct {
		Type      string `json:"Type"`
		Content   string `json:"Content"`
		IsSuccess bool   `json:"IsSuccess"`
	}

	if err := json.Unmarshal(respBody, &serverResponse); err == nil {
		if strings.Contains(serverResponse.Content, "errorText") {
			if strings.Contains(serverResponse.Content, "Nie można zmienić nazwy") {
				return fmt.Errorf("folder creation rejected: invalid or duplicate folder name target")
			}
			return fmt.Errorf("folder creation failed validation on server check matching layout panel")
		}
	}

	return nil
}

// DirMove moves or renames a directory context server-side
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		return fs.ErrorCantDirMove
	}

	srcRemote = strings.Trim(srcRemote, "/")
	dstRemote = strings.Trim(dstRemote, "/")

	// Unify root prefixes with paths to generate full trajectory context
	srcFullPath := strings.Trim(srcFs.root, "/")
	if srcRemote != "" {
		if srcFullPath != "" {
			srcFullPath += "/" + srcRemote
		} else {
			srcFullPath = srcRemote
		}
	}

	dstFullPath := strings.Trim(f.root, "/")
	if dstRemote != "" {
		if dstFullPath != "" {
			dstFullPath += "/" + dstRemote
		} else {
			dstFullPath = dstRemote
		}
	}

	if srcFullPath == "" || dstFullPath == "" {
		return fmt.Errorf("cannot rename root directory context")
	}

	srcParts := strings.Split(srcFullPath, "/")
	dstParts := strings.Split(dstFullPath, "/")

	srcParent := ""
	srcName := srcFullPath
	if len(srcParts) > 1 {
		srcParent = strings.Join(srcParts[:len(srcParts)-1], "/")
		srcName = srcParts[len(srcParts)-1]
	}

	dstParent := ""
	dstName := dstFullPath
	if len(dstParts) > 1 {
		dstParent = strings.Join(dstParts[:len(dstParts)-1], "/")
		dstName = dstParts[len(dstParts)-1]
	}

	// Check if target directory already exists to satisfy rclone specification requirements
	_, err := f.resolveFolderId(ctx, dstFullPath)
	if err == nil {
		return fs.ErrorDirExists
	}

	// Resolve the internal FolderId of the target directory using the shared destination instance
	folderId, err := f.resolveFolderId(ctx, srcFullPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	// Ensure structural validation tokens are loaded on the active shared session context
	if f.token == "" {
		if t, err := f.fetchToken(ctx); err == nil {
			f.token = t
		} else {
			return err
		}
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	// Perform server-side movement / renaming operations depending on structural parent alignment context
	if srcParent != dstParent {
		// 1. Resolve the destination parent directory folder ID structure safely
		dstParentFolderId, err := f.resolveFolderId(ctx, dstParent)
		if err != nil {
			return fs.ErrorDirNotFound
		}

		// 2. Build cross-parent folder moving payload trace parameters
		vals := url.Values{}
		vals.Set("ChomikName", username)
		vals.Set("FolderId", strconv.Itoa(folderId))
		vals.Set("FolderTo", strconv.Itoa(dstParentFolderId))
		vals.Set("__RequestVerificationToken", f.token)

		req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FolderOptions/MoveFolderAction", strings.NewReader(vals.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", formContentType)
		req.Header.Set("User-Agent", defaultUserAgent)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", baseURL)

		refererURL := baseURL + "/" + url.PathEscape(username)
		if srcFullPath != "" {
			for _, segment := range strings.Split(srcFullPath, "/") {
				if segment != "" {
					refererURL += "/" + url.PathEscape(segment)
				}
			}
		}
		req.Header.Set("Referer", refererURL)

		resp, err := f.client.Do(req)
		if err != nil {
			return err
		}
		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}

		fs.Debugf(f, "POST /action/FolderOptions/MoveFolderAction -> status %d body len=%d", resp.StatusCode, len(respBody))
		if resp.StatusCode != 200 {
			return fmt.Errorf("server-side directory move failed with status code: %d", resp.StatusCode)
		}

		// 3. If structural moving also renamed the terminal folder, apply a trailing naming adjustment transaction
		if srcName != dstName {
			valsRename := url.Values{}
			valsRename.Set("ChomikName", username)
			valsRename.Set("FolderId", strconv.Itoa(folderId))
			valsRename.Set("FolderName", dstName)
			valsRename.Set("__RequestVerificationToken", f.token)

			reqRename, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FolderOptions/ChangeNameAction", strings.NewReader(valsRename.Encode()))
			if err != nil {
				return err
			}
			reqRename.Header.Set("Content-Type", formContentType)
			reqRename.Header.Set("User-Agent", defaultUserAgent)
			reqRename.Header.Set("X-Requested-With", "XMLHttpRequest")
			reqRename.Header.Set("Origin", baseURL)
			reqRename.Header.Set("Referer", refererURL)

			respRename, err := f.client.Do(reqRename)
			if err != nil {
				return err
			}
			respRenameBody, err := io.ReadAll(respRename.Body)
			respRename.Body.Close()
			if err != nil {
				return err
			}

			fs.Debugf(f, "POST /action/FolderOptions/ChangeNameAction (chained rename step) -> status %d body len=%d", respRename.StatusCode, len(respRenameBody))
			if respRename.StatusCode != 200 {
				return fmt.Errorf("server-side directory rename trailing step failed with status code: %d", respRename.StatusCode)
			}
		}
	} else {
		// Pure intra-parent directory rename operation matching traditional flow criteria
		vals := url.Values{}
		vals.Set("ChomikName", username)
		vals.Set("FolderId", strconv.Itoa(folderId))
		vals.Set("FolderName", dstName)
		vals.Set("__RequestVerificationToken", f.token)

		req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/action/FolderOptions/ChangeNameAction", strings.NewReader(vals.Encode()))
		if err != nil {
			return err
		}

		req.Header.Set("Content-Type", formContentType)
		req.Header.Set("User-Agent", defaultUserAgent)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", baseURL)

		refererURL := baseURL + "/" + url.PathEscape(username)
		if srcFullPath != "" {
			for _, segment := range strings.Split(srcFullPath, "/") {
				if segment != "" {
					refererURL += "/" + url.PathEscape(segment)
				}
			}
		}
		req.Header.Set("Referer", refererURL)

		resp, err := f.client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}

		fs.Debugf(f, "POST /action/FolderOptions/ChangeNameAction -> status %d body len=%d", resp.StatusCode, len(respBody))
		fs.Debugf(f, "DirMove response body: %s", string(respBody))

		if resp.StatusCode != 200 {
			return fmt.Errorf("directory rename failed with status code: %d", resp.StatusCode)
		}

		var serverResponse struct {
			Type      string `json:"Type"`
			Title     string `json:"Title"`
			IsSuccess bool   `json:"IsSuccess"`
			Content   string `json:"Content"`
		}

		if err := json.Unmarshal(respBody, &serverResponse); err == nil {
			if !serverResponse.IsSuccess || serverResponse.Title == "Brak uprawnień" || strings.Contains(serverResponse.Content, "Nie masz wystarczających uprawnień") {
				return fmt.Errorf("directory rename rejected by backend: %s (Title: %s)", strings.TrimSpace(serverResponse.Content), serverResponse.Title)
			}
		}
	}

	return nil
}

func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	fullPath := strings.Trim(f.root, "/")
	dir = strings.Trim(dir, "/")
	if dir != "" {
		if fullPath != "" {
			fullPath += "/" + dir
		} else {
			fullPath = dir
		}
	}

	if fullPath == "" {
		return fmt.Errorf("cannot remove absolute root account level")
	}

	folderId, err := f.resolveFolderId(ctx, fullPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	respBody, err := f.postFormWithToken(ctx, "/action/FolderOptions/DeleteFolderAction", map[string]string{
		"ChomikName": username,
		"FolderId":   strconv.Itoa(folderId),
	})
	if err != nil {
		return err
	}

	bodyStr := string(respBody)
	if strings.Contains(strings.ToLower(bodyStr), "not found") || strings.Contains(strings.ToLower(bodyStr), "nie znaleziono") {
		return fs.ErrorDirNotFound
	}

	fs.Debugf(f, "Successfully deleted folder %s (ID: %d)", fullPath, folderId)
	return nil
}

func (f *Fs) resolveFolderId(ctx context.Context, fullPath string) (int, error) {
	fullPath = strings.Trim(fullPath, "/")
	if fullPath == "" {
		return 0, nil
	}

	parts := strings.Split(fullPath, "/")
	currentId := 0

	for i, segment := range parts {
		// Use the properly cased username fetched during login, fallback if empty
		username := f.username
		if username == "" {
			username = f.opt.Username
		}

		folderPath := "/" + url.PathEscape(username)
		if i > 0 {
			for _, pathSegment := range parts[:i] {
				folderPath += "/" + url.PathEscape(pathSegment)
			}
		}

		req, err := http.NewRequestWithContext(ctx, "GET", baseURL+folderPath, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("User-Agent", defaultUserAgent)

		resp, err := f.client.Do(req)
		if err != nil {
			return 0, err
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		// Extract and update the verification token to keep it completely fresh
		if tokenMatch := tokenRegex.FindSubmatch(b); len(tokenMatch) >= 2 {
			f.token = string(tokenMatch[1])
		}

		html := string(b)
		fs.Debugf(f, "GET %s (resolveFolderId segment evaluation loop) -> status %d body len=%d", folderPath, resp.StatusCode, len(b))
		escapedSegment := regexp.QuoteMeta(segment)

		reHref := regexp.MustCompile(`(?i)<a\s+href="[^"]*/` + escapedSegment + `"\s+rel="(\d+)"`)
		match := reHref.FindStringSubmatch(html)
		if len(match) < 2 {
			reTitle := regexp.MustCompile(`(?i)rel="(\d+)"\s+title="` + escapedSegment + `"`)
			match = reTitle.FindStringSubmatch(html)
			if len(match) < 2 {
				reTitleRev := regexp.MustCompile(`(?i)title="` + escapedSegment + `"\s+rel="(\d+)"`)
				match = reTitleRev.FindStringSubmatch(html)
			}
		}

		if len(match) < 2 {
			return 0, fs.ErrorDirNotFound
		}

		id, err := strconv.Atoi(match[1])
		if err != nil {
			return 0, err
		}
		currentId = id
	}

	return currentId, nil
}

// -------------------- Object --------------------
type Object struct {
	fsys     *Fs
	remote   string
	size     int64
	fileId   int
	modTime  time.Time
	fileName string
}

func (o *Object) String() string                        { return o.remote }
func (o *Object) Fs() fs.Info                           { return o.fsys }
func (o *Object) Remote() string                      { return o.remote }
func (o *Object) Size() int64                           { return o.size }
func (o *Object) ModTime(ctx context.Context) time.Time { return o.modTime }
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	o.modTime = t
	return nil
}
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", nil
}
func (o *Object) Storable() bool { return true }

func (o *Object) ID() string {
	if o.fileId != 0 {
		return strconv.Itoa(o.fileId)
	}
	return ""
}

func (o *Object) MimeType(ctx context.Context) string {
	return ""
}

func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	gatewayURL := fmt.Sprintf("%s/File.aspx?id=%d", baseURL, o.fileId)

	reqGateway, err := http.NewRequestWithContext(ctx, "GET", gatewayURL, nil)
	if err == nil {
		reqGateway.Header.Set("User-Agent", defaultUserAgent)
		username := o.fsys.username
		if username == "" {
			username = o.fsys.opt.Username
		}
		reqGateway.Header.Set("Referer", baseURL+"/"+url.PathEscape(username))

		respGateway, err := o.fsys.client.Do(reqGateway)
		if err == nil {
			if respGateway.StatusCode == 200 || respGateway.StatusCode == 206 {
				contentType := respGateway.Header.Get("Content-Type")
				if !strings.Contains(strings.ToLower(contentType), "text/html") {
					fs.Debugf(o, "Successfully intercepted binary stream via direct file gateway shortcut")
					return &downloadCounter{ReadCloser: respGateway.Body, obj: o}, nil
				}
			}
			respGateway.Body.Close()
		}
	}

	ajaxURL := baseURL + "/action/FileDetails/Download"
	vals := url.Values{}
	vals.Set("FileId", strconv.Itoa(o.fileId))
	vals.Set("fileId", strconv.Itoa(o.fileId))
	if o.fsys.token != "" {
		vals.Set("__RequestVerificationToken", o.fsys.token)
	}

	reqAjax, err := http.NewRequestWithContext(ctx, "POST", ajaxURL, strings.NewReader(vals.Encode()))
	if err == nil {
		reqAjax.Header.Set("Content-Type", formContentType)
		reqAjax.Header.Set("User-Agent", defaultUserAgent)
		reqAjax.Header.Set("X-Requested-With", "XMLHttpRequest")
		username := o.fsys.username
		if username == "" {
			username = o.fsys.opt.Username
		}
		reqAjax.Header.Set("Referer", baseURL+"/"+url.PathEscape(username))

		respAjax, err := o.fsys.client.Do(reqAjax)
		if err == nil {
			if respAjax.StatusCode == 200 {
				body, err := io.ReadAll(respAjax.Body)
				respAjax.Body.Close()

				if err == nil {
					var dynamicResult map[string]interface{}
					if json.Unmarshal(body, &dynamicResult) == nil {
						var directURL string
						if u, ok := dynamicResult["Url"].(string); ok {
							directURL = u
						}
						if u, ok := dynamicResult["DownloadUrl"].(string); ok {
							directURL = u
						}
						if u, ok := dynamicResult["RedirectUrl"].(string); ok {
							directURL = u
						}

						if directURL != "" {
							reqGet, err := http.NewRequestWithContext(ctx, "GET", directURL, nil)
							if err == nil {
								reqGet.Header.Set("User-Agent", defaultUserAgent)
								respGet, err := o.fsys.client.Do(reqGet)
								if err == nil && (respGet.StatusCode == 200 || respGet.StatusCode == 206) {
									fs.Debugf(o, "Successfully opened download stream via AJAX mirror resolution mapping")
									return &downloadCounter{ReadCloser: respGet.Body, obj: o}, nil
								}
								if err == nil {
									respGet.Body.Close()
								}
							}
						}
					}
				}
			} else {
				respAjax.Body.Close()
			}
		}
	}

	return nil, fmt.Errorf("failed to open source object: all direct gateway and secondary fallback download pipelines were exhausted")
}

type downloadCounter struct {
	io.ReadCloser
	obj       *Object
	bytesRead int64
}

func (dc *downloadCounter) Read(p []byte) (int, error) {
	n, err := dc.ReadCloser.Read(p)
	dc.bytesRead += int64(n)
	if err == io.EOF {
		dc.obj.size = dc.bytesRead
	}
	return n, err
}

func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	if err := o.Remove(ctx); err != nil {
		return err
	}
	_, err := o.fsys.Put(ctx, in, src, options...)
	return err
}

func (o *Object) Remove(ctx context.Context) error {
	return o.fsys.Remove(ctx, o.remote)
}

// -------------------- HTTP / login helpers --------------------
func (f *Fs) login(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", baseURL+"/", nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to fetch homepage: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read homepage: %w", err)
	}

	m := tokenRegex.FindSubmatch(b)
	if len(m) < 2 {
		return fmt.Errorf("initial request token not found on homepage")
	}
	initialToken := string(m[1])

	form := map[string]string{
		"Login":                      f.opt.Username,
		"Password":                   f.opt.Password,
		"__RequestVerificationToken": initialToken,
	}

	_, err = f.postForm(ctx, "/action/Login/TopBarLogin", form)
	if err != nil {
		return fmt.Errorf("login POST failed: %w", err)
	}

	chomikName, err := f.fetchChomikName(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch ChomikName: %w", err)
	}
	f.username = chomikName

	// Harvest our operational verification token cleanly directly from our user profile landing layout page space
	token, err := f.fetchToken(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch operational token: %w", err)
	}
	f.token = token

	return nil
}

func (f *Fs) fetchChomikName(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/"+url.PathEscape(f.opt.Username), nil)
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	html := string(b)
	fs.Debugf(f, "GET /%s (fetchChomikName validation call) -> status %d body len=%d", f.opt.Username, resp.StatusCode, len(b))

	re := regexp.MustCompile(`<title>[^<]*użytkownika\s+([^<\s]+)`)
	m := re.FindStringSubmatch(html)
	if len(m) >= 2 {
		return strings.TrimSpace(m[1]), nil
	}

	return "", fmt.Errorf("chomik name not found in title")
}

func (f *Fs) fetchToken(ctx context.Context) (string, error) {
	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/"+url.PathEscape(username), nil)
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	fs.Debugf(f, "GET /%s (fetchToken fallback call) -> status %d body len=%d", username, resp.StatusCode, len(b))
	m := tokenRegex.FindSubmatch(b)
	if len(m) < 2 {
		return "", errTokenNotFound
	}
	return string(m[1]), nil
}

func (f *Fs) getRootFolderId(ctx context.Context) (int, error) {
	username := f.username
	if username == "" {
		username = f.opt.Username
	}

	req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/"+url.PathEscape(username), nil)
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)

	re := regexp.MustCompile(`data-folder-id="(\d+)"`)
	m := re.FindStringSubmatch(string(b))
	if len(m) < 2 {
		return 0, fmt.Errorf("root folder id not found")
	}
	return strconv.Atoi(m[1])
}

func (f *Fs) postForm(ctx context.Context, path string, form map[string]string) ([]byte, error) {
	urlStr := baseURL + path

	vals := url.Values{}
	for k, v := range form {
		vals.Set(k, v)
	}
	bodyStr := vals.Encode()
	req, _ := http.NewRequestWithContext(ctx, "POST", urlStr, strings.NewReader(bodyStr))
	req.Header.Set("Content-Type", formContentType)
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)

	fs.Debugf(f, "POST %s -> status %d body len=%d", path, resp.StatusCode, len(b))
	fs.Debugf(f, "POST %s snippet: %.1000s", path, string(b))

	if resp.StatusCode != 200 && resp.StatusCode != 302 {
		return b, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return b, nil
}

func (f *Fs) postFormWithToken(ctx context.Context, path string, form map[string]string) ([]byte, error) {
	if f.token == "" {
		if t, err := f.fetchToken(ctx); err == nil {
			f.token = t
		} else {
			return nil, err
		}
	}
	form["__RequestVerificationToken"] = f.token
	return f.postForm(ctx, path, form)
}

func (f *Fs) multipartUpload(ctx context.Context, uploadURL string, fieldName string, src *localObjectInfo) ([]byte, error) {
	file, err := os.Open(src.path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, err := w.CreateFormFile(fieldName, src.remote)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(fw, file); err != nil {
		return nil, err
	}
	w.Close()

	req, _ := http.NewRequestWithContext(ctx, "POST", uploadURL, &b)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respB, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("upload status %d: %s", resp.StatusCode, strings.TrimSpace(string(respB)))
	}
	return respB, nil
}

// -------------------- localObjectInfo --------------------
type localObjectInfo struct {
	remote string
	path   string
	size   int64
	mod    time.Time
}

func (o *localObjectInfo) Remote() string                        { return o.remote }
func (o *localObjectInfo) Size() int64                           { return o.size }
func (o *localObjectInfo) ModTime(ctx context.Context) time.Time { return o.mod }
func (o *localObjectInfo) Fs() fs.Info                           { return nil }
func (o *localObjectInfo) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", nil
}
func (o *localObjectInfo) Storable() bool { return true }