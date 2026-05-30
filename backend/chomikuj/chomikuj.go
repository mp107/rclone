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

func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
    opt := Options{}
    if err := configstruct.Set(m, &opt); err != nil {
        return nil, err
    }

    f := &Fs{
        name:   name,
        root:   strings.Trim(root, "/"),
        opt:    opt,
        client: &http.Client{Timeout: 30 * time.Second},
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
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
    // Normalize dir -> folderId
    folderId := 0
    dir = strings.Trim(dir, "/")
    if dir != "" {
        if id, err := strconv.Atoi(dir); err == nil {
            folderId = id
        } else {
            // non-numeric dir: treat as root for now
            folderId = 0
        }
    }

    respBody, err := f.postForm(ctx, "/action/tree/GetFolderChildrenHtml", map[string]string{
        "chomikName": f.opt.Username,
        "folderId":   strconv.Itoa(folderId),
        "ticks":      "0",
    })
    // postForm may return body even on non-200 for debugging; if no body and error, return it
    if err != nil && len(respBody) == 0 {
        return nil, err
    }

    // Try JSON wrapper first: {"Status":1,"Html":null} or {"Status":1,"Html":"<...>"}
    type folderResp struct {
        Status int     `json:"Status"`
        Html   *string `json:"Html"`
    }
    var fr folderResp
    if json.Unmarshal(respBody, &fr) == nil {
        fs.Debugf(f, "GetFolderChildrenHtml JSON Status=%d HtmlNil=%v", fr.Status, fr.Html == nil)
        if fr.Status == 1 && fr.Html == nil {
            // existing but empty folder
            return fs.DirEntries{}, nil
        }
        if fr.Status == 1 && fr.Html != nil {
            return f.parseFolderHtml(ctx, folderId, *fr.Html)
        }
        if fr.Status == 0 {
            return nil, fs.ErrorDirNotFound
        }
        // fallthrough to try parsing raw body as HTML
    }

    // Not JSON or JSON unmarshal failed: treat respBody as raw HTML
    html := string(respBody)
    fs.Debugf(f, "GetFolderChildrenHtml folderId=%d response len=%d", folderId, len(html))
    fs.Debugf(f, "GetFolderChildrenHtml snippet: %.400s", html)

    // Quick checks for server-side "not found" or login page
    lower := strings.ToLower(html)
    if strings.Contains(lower, "folder not found") || strings.Contains(lower, "nie znaleziono") {
        return nil, fs.ErrorDirNotFound
    }
    if strings.Contains(lower, "login") && strings.Contains(lower, "password") {
        return nil, fmt.Errorf("chomikuj: not authenticated or token missing")
    }

    return f.parseFolderHtml(ctx, folderId, html)
}

// -------------------- helpery parsujące --------------------


func (f *Fs) parseFolderHtml(ctx context.Context, folderId int, html string) (fs.DirEntries, error) {
    entries := make(fs.DirEntries, 0, 32)

    // Regex patterns (tweak if HTML changes)
    folderRe := regexp.MustCompile(`(?i)data-folder-id=["']?(\d+)["']?[^>]*>(?:\s*<[^>]+>)*\s*([^<]+)\s*<`)
    folderAltRe := regexp.MustCompile(`(?i)href=["'][^"']*/folder/(\d+)["'][^>]*>([^<]+)</a>`)
    fileRe := regexp.MustCompile(`(?i)data-file-id=["']?(\d+)["']?[^>]*>(?:[\s\S]*?)class=["']?fileName["']?[^>]*>([^<]+)</`)
    fileAltRe := regexp.MustCompile(`(?i)data-id=["']?(\d+)["']?[^>]*title=["']([^"']+)["']`)

    // FOLDERS
    seenFolders := map[string]bool{}
    for _, m := range folderRe.FindAllStringSubmatch(html, -1) {
        if len(m) < 3 {
            continue
        }
        id := strings.TrimSpace(m[1])
        name := strings.TrimSpace(htmlUnescape(m[2]))
        if id == "" || name == "" || seenFolders[id] {
            continue
        }
        seenFolders[id] = true
        d := fs.NewDir(name, time.Time{})
        d.SetSize(0)
        entries = append(entries, d)
    }
    for _, m := range folderAltRe.FindAllStringSubmatch(html, -1) {
        if len(m) < 3 {
            continue
        }
        id := strings.TrimSpace(m[1])
        name := strings.TrimSpace(htmlUnescape(m[2]))
        if id == "" || name == "" || seenFolders[id] {
            continue
        }
        seenFolders[id] = true
        d := fs.NewDir(name, time.Time{})
        d.SetSize(0)
        entries = append(entries, d)
    }

    // FILES
    seenFiles := map[string]bool{}
    for _, m := range fileRe.FindAllStringSubmatch(html, -1) {
        if len(m) < 3 {
            continue
        }
        id := strings.TrimSpace(m[1])
        name := strings.TrimSpace(htmlUnescape(m[2]))
        if id == "" || name == "" || seenFiles[id] {
            continue
        }
        seenFiles[id] = true

        size := int64(0)
        date := time.Time{}

        szRe := regexp.MustCompile(fmt.Sprintf(`(?i)data-file-id=["']?%s["']?[\s\S]*?class=["']?fileSize["']?[^>]*>\s*([^<]+)\s*<`, regexp.QuoteMeta(id)))
        if sm := szRe.FindStringSubmatch(html); len(sm) >= 2 {
            if b, err := parseSize(strings.TrimSpace(sm[1])); err == nil {
                size = b
            }
        }

        dateReLocal := regexp.MustCompile(fmt.Sprintf(`(?i)data-file-id=["']?%s["']?[\s\S]*?class=["']?fileDate["']?[^>]*>\s*([^<]+)\s*<`, regexp.QuoteMeta(id)))
        if dm := dateReLocal.FindStringSubmatch(html); len(dm) >= 2 {
            if t, err := tryParseDate(strings.TrimSpace(dm[1])); err == nil {
                date = t
            }
        }

        remote := fmt.Sprintf("%d/%s", folderId, id)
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

    for _, m := range fileAltRe.FindAllStringSubmatch(html, -1) {
        if len(m) < 3 {
            continue
        }
        id := strings.TrimSpace(m[1])
        name := strings.TrimSpace(htmlUnescape(m[2]))
        if id == "" || name == "" || seenFiles[id] {
            continue
        }
        seenFiles[id] = true

        size := int64(0)
        szRe := regexp.MustCompile(fmt.Sprintf(`(?i)data-id=["']?%s["']?[\s\S]*?class=["']?fileSize["']?[^>]*>\s*([^<]+)\s*<`, regexp.QuoteMeta(id)))
        if sm := szRe.FindStringSubmatch(html); len(sm) >= 2 {
            if b, err := parseSize(strings.TrimSpace(sm[1])); err == nil {
                size = b
            }
        }

        remote := fmt.Sprintf("%d/%s", folderId, id)
        obj := &Object{
            fsys:     f,
            remote:   remote,
            size:     size,
            fileId:   mustAtoi(id),
            fileName: name,
        }
        entries = append(entries, obj)
    }

    // If nothing found, return empty list (existing but empty folder)
    if len(entries) == 0 {
        fs.Debugf(f, "parseFolderHtml: parsed 0 entries for folderId=%d; returning empty list", folderId)
        return fs.DirEntries{}, nil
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
    parts := strings.Split(strings.Trim(remote, "/"), "/")
    if len(parts) == 0 {
        return nil, fs.ErrorObjectNotFound
    }
    fileId, err := strconv.Atoi(parts[len(parts)-1])
    if err != nil || fileId == 0 {
        return nil, fs.ErrorObjectNotFound
    }
    return &Object{
        fsys:   f,
        remote: remote,
        fileId: fileId,
    }, nil
}

// -------------------- Put (upload) --------------------

func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
    folderId := 0
    if f.root != "" {
        if id, err := strconv.Atoi(strings.Trim(f.root, "/")); err == nil {
            folderId = id
        }
    }
    if folderId == 0 {
        return nil, fs.ErrorNotImplemented
    }

    respBody, err := f.postForm(ctx, "/action/Upload/GetUrl", map[string]string{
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
        remote: src.Remote(),
        path:   tmpFile.Name(),
        size:   src.Size(),
        mod:    src.ModTime(ctx),
    }

    uploadResp, err := f.multipartUpload(ctx, j.Url, "files", fakeSrc)
    if err != nil {
        return nil, err
    }

    var ur map[string]interface{}
    if err := json.Unmarshal(uploadResp, &ur); err == nil {
        if v, ok := ur["FileId"]; ok {
            if idf, ok := v.(float64); ok {
                fileId := int(idf)
                obj := &Object{
                    fsys:   f,
                    remote: fmt.Sprintf("%d/%d", folderId, fileId),
                    fileId: fileId,
                    size:   src.Size(),
                }
                return obj, nil
            }
        }
    }

    obj := &Object{
        fsys:   f,
        remote: fmt.Sprintf("%d/%s", folderId, src.Remote()),
        size:   src.Size(),
    }
    return obj, nil
}

// -------------------- Remove / Mkdir / Rmdir --------------------

func (f *Fs) Remove(ctx context.Context, remote string) error {
    parts := strings.Split(strings.Trim(remote, "/"), "/")
    if len(parts) == 0 {
        return fs.ErrorObjectNotFound
    }
    fileIdStr := parts[len(parts)-1]
    fileId, err := strconv.Atoi(fileIdStr)
    if err != nil || fileId == 0 {
        return fs.ErrorObjectNotFound
    }

    if f.token == "" {
        if t, err := f.fetchToken(ctx); err == nil {
            f.token = t
        } else {
            return err
        }
    }

    respBody, err := f.postFormWithToken(ctx, "/action/FileOptions/DeleteFileAction", map[string]string{
        "ChomikName": f.opt.Username,
        "FileId":     strconv.Itoa(fileId),
    })
    if err != nil {
        return err
    }

    var jr map[string]interface{}
    if err := json.Unmarshal(respBody, &jr); err == nil {
        if v, ok := jr["Success"]; ok {
            if b, ok := v.(bool); ok && b {
                return nil
            }
        }
        if v, ok := jr["success"]; ok {
            if b, ok := v.(bool); ok && b {
                return nil
            }
        }
        if v, ok := jr["Result"]; ok {
            if s, ok := v.(string); ok && strings.EqualFold(s, "ok") {
                return nil
            }
        }
    }

    bodyStr := strings.TrimSpace(string(respBody))
    if strings.EqualFold(bodyStr, "OK") || strings.Contains(strings.ToLower(bodyStr), `"success":true`) {
        return nil
    }

    if strings.Contains(strings.ToLower(bodyStr), "not found") || strings.Contains(strings.ToLower(bodyStr), "nie znaleziono") {
        return fs.ErrorObjectNotFound
    }

    return fs.ErrorCantPurge
}

func (f *Fs) Mkdir(ctx context.Context, dir string) error {
    _, err := f.postFormWithToken(ctx, "/action/FolderOptions/NewFolderAction", map[string]string{
        "ChomikName":           f.opt.Username,
        "FolderName":           dir,
        "FolderId":             "0",
        "AdultContent":         "false",
        "Password":             "",
        "NewFolderSetPassword": "false",
    })
    return err
}

func (f *Fs) Rmdir(ctx context.Context, dir string) error {
    id := 0
    if idv, err := strconv.Atoi(strings.Trim(dir, "/")); err == nil {
        id = idv
    }
    if id == 0 {
        return fs.ErrorDirNotFound
    }
    _, err := f.postFormWithToken(ctx, "/action/FolderOptions/DeleteFolderAction", map[string]string{
        "ChomikName": f.opt.Username,
        "FolderId":   strconv.Itoa(id),
    })
    return err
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
    downloadURL := fmt.Sprintf("%s/action/FileDetails/Download?fileId=%d", baseURL, o.fileId)

    req, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
    if err != nil {
        return nil, err
    }
    req.Header.Set("User-Agent", defaultUserAgent)

    resp, err := o.fsys.client.Do(req)
    if err != nil {
        return nil, err
    }
    if resp.StatusCode != 200 {
        body, _ := io.ReadAll(resp.Body)
        resp.Body.Close()
        return nil, fmt.Errorf("download failed: %s", strings.TrimSpace(string(body)))
    }
    return resp.Body, nil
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
    form := map[string]string{
        "Login":    f.opt.Username,
        "Password": f.opt.Password,
    }
    _, err := f.postForm(ctx, "/action/Login/TopBarLogin", form)
    if err != nil {
        return err
    }
    f.username = f.opt.Username
    token, err := f.fetchToken(ctx)
    if err != nil {
        return err
    }
    f.token = token
    return nil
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
    fs.Debugf(f, "POST %s snippet: %.1000s", path, string(b))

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