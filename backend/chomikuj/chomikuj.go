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
    "time"

    "github.com/rclone/rclone/fs"
    "github.com/rclone/rclone/fs/config/configmap"
    "github.com/rclone/rclone/fs/config/configstruct"
    "github.com/rclone/rclone/fs/hash"
)

const baseURL = "https://chomikuj.pl"

var (
    errRequestFailed = errors.New("request failed")
    errTokenNotFound = errors.New("token not found")

    tokenRegex       = regexp.MustCompile(`__RequestVerificationToken(?:.*?)value=\"(.*?)\"`)
    defaultUserAgent = "rclone-chomikuj/1.0"
    formContentType  = "application/x-www-form-urlencoded"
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

// Dodaj do sekcji import:
// "net/http/cookiejar"

func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
    opt := Options{}
    if err := configstruct.Set(m, &opt); err != nil {
        return nil, err
    }

    // Inicjalizacja kontenera na ciasteczka sesyjne
    jar, err := cookiejar.New(nil)
    if err != nil {
        return nil, fmt.Errorf("failed to create cookie jar: %w", err)
    }

    f := &Fs{
        name:   name,
        root:   strings.Trim(root, "/"),
        opt:    opt,
        client: &http.Client{
            Timeout: 30 * time.Second,
            Jar:     jar, // <--- PRZYPISANIE JAR
        },
    }

    f.features = (&fs.Features{
        CaseInsensitive:         false,
        CanHaveEmptyDirectories: true,
    }).Fill(ctx, f)

    if err := f.login(ctx); err != nil {
        return nil, fmt.Errorf("login failed: %w", err)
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
// List: dir = "" → root użytkownika, dir = "<folderId>" → podfolder
// List: dir = "" → f.root context, dir = "<subfolder>" → nested relative paths
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
    dir = strings.Trim(dir, "/")
    folderId := 0
    
    // 1. Merge the structural backend root with rclone's targeted subdirectory execution context
    fullPath := strings.Trim(f.root, "/")
    if dir != "" {
        if fullPath != "" {
            fullPath += "/" + dir
        } else {
            fullPath = dir
        }
    }

    // 2. Build the URL systematically by escaping path segments individually 
    // to preserve structural directory slashes
    folderPath := "/" + url.PathEscape(f.opt.Username)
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

    // Added debug logging to display visibility for directory checking requests
    fs.Debugf(f, "GET %s -> status %d body len=%d", folderPath, resp.StatusCode, len(respBody))

    // Capture the contextual page verification token for download actions
    if tokenMatch := tokenRegex.FindSubmatch(respBody); len(tokenMatch) >= 2 {
        f.token = string(tokenMatch[1])
    }

    lower := strings.ToLower(html)
    // FIX: Match exact error phrases and explicit 404 states rather than generic terms
    if strings.Contains(lower, "folder nie istnieje") || strings.Contains(lower, "strona nie istnieje") || resp.StatusCode == 404 {
        return nil, fs.ErrorDirNotFound
    }

    return f.parseFolderHtml(ctx, dir, folderId, html)
}

// -------------------- helpery parsujące --------------------
func (f *Fs) parseFolderHtml(ctx context.Context, dir string, folderId int, html string) (fs.DirEntries, error) {
	entries := make(fs.DirEntries, 0, 32)

	// 0. PRE-FILTER: REMOVE RECOMMENDATIONS + other noise
	reRemoveRecommendations := regexp.MustCompile(`(?s)<div[^>]*class=["'][^"']*recommend_(?:panel|content|text)[^"']*["'][^>]*>.*?</div>\s*</div>`)
	html = reRemoveRecommendations.ReplaceAllString(html, "")

	// Also remove the cookies/terms overlay if it appears
	html = regexp.MustCompile(`(?s)<div id="acceptChomikujTerms[^>]*>.*?</div>`).ReplaceAllString(html, "")

	// 1. PARSE FOLDERS
	// Isolate the actual folders list section to prevent parsing the global sidebar tree navigation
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

		// Skip root or duplicate folders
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

	// 2. PARSE FILES
	blocks := strings.Split(html, "fileItemContainer")
	seenFiles := map[string]bool{}

	idRe := regexp.MustCompile(`(?i)fileIdContainer["'\s]*rel=["'](\d+)["']`)
	// FIX: Match files of any extension layout by targeting the generic 'filename' class wrapper block
	nameRe := regexp.MustCompile(`(?i)class=["'][^"']*filename[^"']*["'][^>]*>[\s\S]*?<a[^>]*>([\s\S]*?)</a>`)
	sizeRe := regexp.MustCompile(`(?i)<li><span>([\d.,]+\s*[A-Za-z]+)</span></li>`)
	dateRe := regexp.MustCompile(`(?i)<span class=["']date["']>([^<]+)</span>`)
	stripTagsRe := regexp.MustCompile(`<[^>]+>`)

	for _, block := range blocks[1:] {
		// Skip server-side recommended files completely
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
    remote = strings.Trim(remote, "/")
    if remote == "" {
        return nil, fs.ErrorObjectNotFound
    }

    // Split target into parent directory and target filename
    parts := strings.Split(remote, "/")
    dir := ""
    filename := remote
    if len(parts) > 1 {
        dir = strings.Join(parts[:len(parts)-1], "/")
        filename = parts[len(parts)-1]
    }

    // Look up parent directory layout to harvest the true ID/metadata
    entries, err := f.List(ctx, dir)
    if err != nil {
        // FIX: If the parent directory is completely missing, the target object 
        // within it is implicitly not found. Returning ErrorObjectNotFound allows 
        // rclone to gracefully proceed with creation/upload workflows.
        if errors.Is(err, fs.ErrorDirNotFound) {
            return nil, fs.ErrorObjectNotFound
        }
        return nil, err
    }

    for _, entry := range entries {
        if obj, ok := entry.(*Object); ok {
            if obj.fileName == filename {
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

	// Extract the plain terminal filename cleanly
	elements := strings.Split(remotePath, "/")
	fileName := elements[len(elements)-1]

	// 1. Handle rclone's copy structural layout quirk.
	// If f.root contains or matches the targeted filename, strip it to resolve the true parent directory.
	if fullPath == remotePath {
		fullPath = ""
	} else if strings.HasSuffix(fullPath, "/"+remotePath) {
		fullPath = strings.TrimSuffix(fullPath, "/"+remotePath)
	} else {
		// Fallback to standard layout handling if remotePath contains relative directory paths
		if len(elements) > 1 {
			remoteDir := strings.Join(elements[:len(elements)-1], "/")
			if fullPath != "" {
				fullPath += "/" + remoteDir
			} else {
				fullPath = remoteDir
			}
		}
	}

	// Resolve the verified parent directory path string down to its absolute numerical ID mapping
	folderId, err := f.resolveFolderId(ctx, fullPath)
	if err != nil {
		return nil, fs.ErrorDirNotFound
	}

	// 2. Request backend upload mirror target URL using authenticated token wrapper
	respBody, err := f.postFormWithToken(ctx, "/action/Upload/GetUrl", map[string]string{
		"accountname": f.opt.Username,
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

	// 3. Buffer stream into local temp disk to safely compute multipart size envelopes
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
		remote: fileName, // Use plain terminal filename to match browser multi-part field expectations
		path:   tmpFile.Name(),
		size:   src.Size(),
		mod:    src.ModTime(ctx),
	}

	// 4. Dispatch multi-part upload binary target payload with accurate array name wrapping
	uploadResp, err := f.multipartUpload(ctx, j.Url, "files[]", fakeSrc)
	if err != nil {
		return nil, err
	}

	// 5. Parse contextual inner file ID arrays returned by server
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

// -------------------- Remove / Mkdir / Rmdir --------------------
func (f *Fs) Remove(ctx context.Context, remote string) error {
	remote = strings.Trim(remote, "/")
	if remote == "" {
		return fs.ErrorObjectNotFound
	}

	parts := strings.Split(remote, "/")
	dir := ""
	if len(parts) > 1 {
		dir = strings.Join(parts[:len(parts)-1], "/")
	}

	// 1. Resolve the object dynamically to extract its backend fileId mapping
	obj, err := f.NewObject(ctx, remote)
	if err != nil {
		return err
	}
	chomikObj, ok := obj.(*Object)
	if !ok {
		return fs.ErrorObjectNotFound
	}
	fileId := chomikObj.fileId

	// 2. Resolve the absolute layout directory path down to its structural numeric ID
	fullPath := strings.Trim(f.root, "/")
	if dir != "" {
		if fullPath != "" {
			fullPath += "/" + dir
		} else {
			fullPath = dir
		}
	}
	folderId, err := f.resolveFolderId(ctx, fullPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	// 3. Replicate browser deletion behavior gathered from the HAR log
	// Step 1: POST to the preliminary layout delete files gate to set state context
	_, _ = f.postFormWithToken(ctx, "/action/fileDetails/deleteFiles", map[string]string{
		"chomikName": f.opt.Username,
		"folderId":   strconv.Itoa(folderId),
		"Files":      strconv.Itoa(fileId),
	})

	// Step 2: POST to confirm and execute the absolute deletion action panel payload
	respBody, err := f.postFormWithToken(ctx, "/action/FileDetails/DeleteFilesAction", map[string]string{
		"ChomikName": f.opt.Username,
		"FolderId":   strconv.Itoa(folderId),
		"Files":      strconv.Itoa(fileId),
		"FolderTo":   "0",
	})
	if err != nil {
		return err
	}

	// 4. Validate the JSON envelope layout response text returned by the server
	var serverResponse struct {
		Type      string `json:"Type"`
		IsSuccess bool   `json:"IsSuccess"`
		Content   string `json:"Content"`
	}

	if err := json.Unmarshal(respBody, &serverResponse); err == nil {
		if serverResponse.IsSuccess || strings.Contains(serverResponse.Content, "usunięte") {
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
	// 1. Combine backend root and the relative dir parameter
	fullPath := strings.Trim(f.root, "/")
	dir = strings.Trim(dir, "/")
	if dir != "" {
		if fullPath != "" {
			fullPath += "/" + dir
		} else {
			fullPath = dir
		}
	}

	// If the resulting target name is empty, we are at the root account level which always exists
	if fullPath == "" {
		return nil
	}

	// Isolate the parent directory path and the targeted terminal directory name
	parentPath := ""
	folderName := fullPath
	if idx := strings.LastIndex(fullPath, "/"); idx != -1 {
		parentPath = fullPath[:idx]
		folderName = fullPath[idx+1:]
	}

	// Resolve the absolute layout directory path down to its structural numeric parent ID
	parentFolderId, err := f.resolveFolderId(ctx, parentPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	// 2. Submit the creation request to the remote endpoint targeting the verified parent ID
	respBody, err := f.postFormWithToken(ctx, "/action/FolderOptions/NewFolderAction", map[string]string{
		"ChomikName":           f.opt.Username, 
		"FolderName":           folderName,
		"FolderId":             strconv.Itoa(parentFolderId), // Pass the resolved numerical parent ID
		"AdultContent":         "false",
		"Password":             "",
		"NewFolderSetPassword": "false",
	})
	if err != nil {
		return err
	}

	// 3. Inspect the JSON envelope structure to catch UI form validations
	var serverResponse struct {
		Type       string `json:"Type"`
		Content    string `json:"Content"`
		IsSuccess  bool   `json:"IsSuccess"`
	}
	
	if err := json.Unmarshal(respBody, &serverResponse); err == nil {
		// Check if the server injected validation text back into the UI modal content
		if strings.Contains(serverResponse.Content, "errorText") {
			// Extract a readable error message snippet from the HTML block if possible
			if strings.Contains(serverResponse.Content, "Nie można zmienić nazwy") {
				return fmt.Errorf("folder creation rejected: invalid or duplicate folder name target")
			}
			return fmt.Errorf("folder creation failed validation on server check matching layout panel")
		}
	}

	return nil
}

func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	// Combine backend root context and sub-path to track down absolute position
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

	// Resolve target directory layout path to its internal numeric ID
	folderId, err := f.resolveFolderId(ctx, fullPath)
	if err != nil {
		return fs.ErrorDirNotFound
	}

	// Dispatch the form authenticated deletion instruction payload
	respBody, err := f.postFormWithToken(ctx, "/action/FolderOptions/DeleteFolderAction", map[string]string{
		"ChomikName": f.opt.Username,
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

// resolveFolderId traverses an absolute folder path segment by segment 
// and returns its contextual numerical FolderId by parsing the parent layouts.
func (f *Fs) resolveFolderId(ctx context.Context, fullPath string) (int, error) {
	fullPath = strings.Trim(fullPath, "/")
	if fullPath == "" {
		return 0, nil // Root folder is always 0
	}

	parts := strings.Split(fullPath, "/")
	currentId := 0

	for i, segment := range parts {
		parentPath := ""
		if i > 0 {
			parentPath = strings.Join(parts[:i], "/")
		}

		// Construct the path to request the parent layout context
		folderPath := "/" + url.PathEscape(f.opt.Username)
		if parentPath != "" {
			folderPath += "/" + url.PathEscape(parentPath)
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

		html := string(b)
		escapedSegment := regexp.QuoteMeta(segment)

		// Regular expressions to match the segment token's ID attribute mapping
		// Matches things like: <a href="/binotaki/test1" rel="4" title="test1">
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

func (o *Object) String() string                      { return o.remote }
func (o *Object) Fs() fs.Info                         { return o.fsys }
func (o *Object) Remote() string                      { return o.remote }
func (o *Object) Size() int64                         { return o.size }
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

// Open – pobieranie pliku z Chomikuj
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	// Strategy 1: Direct File Gateway Shortcut (GET /File.aspx?id=...)
	gatewayURL := fmt.Sprintf("%s/File.aspx?id=%d", baseURL, o.fileId)
	
	reqGateway, err := http.NewRequestWithContext(ctx, "GET", gatewayURL, nil)
	if err == nil {
		reqGateway.Header.Set("User-Agent", defaultUserAgent)
		reqGateway.Header.Set("Referer", baseURL+"/"+url.PathEscape(o.fsys.opt.Username))
		
		respGateway, err := o.fsys.client.Do(reqGateway)
		if err == nil {
			if respGateway.StatusCode == 200 || respGateway.StatusCode == 206 {
				contentType := respGateway.Header.Get("Content-Type")
				if !strings.Contains(strings.ToLower(contentType), "text/html") {
					fs.Debugf(o, "Successfully intercepted binary stream via direct file gateway shortcut")
					// Wrap stream in a counter to correct the imprecise listing size dynamically
					return &downloadCounter{ReadCloser: respGateway.Body, obj: o}, nil
				}
			}
			respGateway.Body.Close()
		}
	}

	// Strategy 2: Formal AJAX Request Pipeline (POST /action/FileDetails/Download)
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
		reqAjax.Header.Set("Referer", baseURL+"/"+url.PathEscape(o.fsys.opt.Username))

		respAjax, err := o.fsys.client.Do(reqAjax)
		if err == nil {
			if respAjax.StatusCode == 200 {
				body, err := io.ReadAll(respAjax.Body)
				respAjax.Body.Close()
				
				if err == nil {
					var dynamicResult map[string]interface{}
					if json.Unmarshal(body, &dynamicResult) == nil {
						var directURL string
						if u, ok := dynamicResult["Url"].(string); ok { directURL = u }
						if u, ok := dynamicResult["DownloadUrl"].(string); ok { directURL = u }
						if u, ok := dynamicResult["RedirectUrl"].(string); ok { directURL = u }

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

// downloadCounter intercepts the live read stream and updates the object's 
// size metadata with the exact true byte size immediately upon reaching EOF.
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
	// 1. GET the homepage to grab the initial token and establish a session cookie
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

	// 2. Log in to Chomikuj with the token included
	form := map[string]string{
		"Login":                      f.opt.Username,
		"Password":                   f.opt.Password,
		"__RequestVerificationToken": initialToken,
	}

	_, err = f.postForm(ctx, "/action/Login/TopBarLogin", form)
	if err != nil {
		return fmt.Errorf("login POST failed: %w", err)
	}

	// 3. Fetch the real ChomikName
	chomikName, err := f.fetchChomikName(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch ChomikName: %w", err)
	}
	f.username = chomikName

	// 4. Fetch the token for folder operations
	token, err := f.fetchFolderToken(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch folder token: %w", err)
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

    // Przykład:
    // <title>Pliki użytkownika binotaki - Chomikuj.pl</title>
    re := regexp.MustCompile(`<title>[^<]*użytkownika\s+([^<\s]+)`)
    m := re.FindStringSubmatch(html)
    if len(m) >= 2 {
        return strings.TrimSpace(m[1]), nil
    }

    return "", fmt.Errorf("chomik name not found in title")
}

func (f *Fs) fetchFolderToken(ctx context.Context) (string, error) {
    req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/action/FolderOptions/NewFolder", nil)
    req.Header.Set("User-Agent", defaultUserAgent)

    resp, err := f.client.Do(req)
    if err != nil {
        return "", err
    }
    defer resp.Body.Close()

    b, _ := io.ReadAll(resp.Body)

    m := tokenRegex.FindSubmatch(b)
    if len(m) < 2 {
        return "", errTokenNotFound
    }

    return string(m[1]), nil
}

func (f *Fs) fetchToken(ctx context.Context) (string, error) {
    req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/"+url.PathEscape(f.opt.Username), nil)
    req.Header.Set("User-Agent", defaultUserAgent)
    resp, err := f.client.Do(req)
    if err != nil {
        return "", err
    }
    defer resp.Body.Close()
    b, _ := io.ReadAll(resp.Body)
    m := tokenRegex.FindSubmatch(b)
    if len(m) < 2 {
        return "", errTokenNotFound
    }
    return string(m[1]), nil
}

func (f *Fs) getRootFolderId(ctx context.Context) (int, error) {
    req, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/"+url.PathEscape(f.opt.Username), nil)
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

    // Debug logs so --dump bodies and -vv show something useful
    fs.Debugf(f, "POST %s -> status %d body len=%d", path, resp.StatusCode, len(b))
    fs.Debugf(f, "POST %s snippet: %.100000s", path, string(b))

    // Return body even if status is not 200 so caller can inspect it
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