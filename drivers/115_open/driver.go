package _115_open

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/cmd/flags"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

type Open115 struct {
	model.Storage
	Addition
	client     *sdk.Client
	limiter    *rate.Limiter
	parentPath string
}

func (d *Open115) Config() driver.Config {
	return config
}

func (d *Open115) GetAddition() driver.Additional {
	return &d.Addition
}

// onTokenRefreshed persists the rotated token pair. 115 Open refresh tokens are
// single use: once a new one is issued the previous one is rejected, so a lost
// write would leave the storage broken after a restart.
//
// The SDK assigns the response to its own fields before invoking this callback,
// so an empty refresh token in the response would also clear the value used by
// the next refresh request. Restore both states from the addition, which keeps
// the last usable token when the field is missing.
func (d *Open115) onTokenRefreshed(accessToken, refreshToken string) {
	if accessToken != "" {
		d.Addition.AccessToken = accessToken
	}
	if refreshToken != "" {
		d.Addition.RefreshToken = refreshToken
	}
	if d.client != nil {
		d.client.SetAccessToken(d.Addition.AccessToken)
		d.client.SetRefreshToken(d.Addition.RefreshToken)
	}
	op.MustSaveDriverStorage(d)
}

func (d *Open115) Init(ctx context.Context) error {
	if d.Addition.AccessToken == "" && d.Addition.RefreshToken == "" {
		return errors.New("access token or refresh token is required")
	}
	d.client = sdk.New(sdk.WithRestyClient(newAPIClient()),
		sdk.WithRefreshToken(d.Addition.RefreshToken),
		sdk.WithAccessToken(d.Addition.AccessToken),
		sdk.WithOnRefreshToken(d.onTokenRefreshed))
	if flags.Debug || flags.Dev {
		d.client.SetDebug(true)
	}
	if d.Addition.AccessToken == "" {
		// Without an access token the SDK would send an unauthenticated request
		// first and only then refresh, surfacing a misleading "40100000 参数错误".
		if _, err := d.client.RefreshToken(ctx); err != nil {
			return err
		}
	}
	_, err := d.client.UserInfo(ctx)
	if err != nil {
		return err
	}
	if d.Addition.LimitRate > 0 {
		d.limiter = rate.NewLimiter(rate.Limit(d.Addition.LimitRate), 1)
	}
	if d.PageSize <= 0 {
		d.PageSize = 200
	} else if d.PageSize > 1150 {
		d.PageSize = 1150
	}

	// add parent path
	d.parentPath = "/"
	if d.GetRootId() != d.Config().DefaultRoot {
		folderInfo, err := d.client.GetFolderInfo(ctx, d.GetRootId())
		if err != nil {
			return err
		}

		if folderInfo.FileID != d.Config().DefaultRoot {
			d.parentPath = stdpath.Join(d.parentPath, folderInfo.FileName)
		}

		parentPaths := folderInfo.Paths
		slices.Reverse(parentPaths)
		for _, parentPathInfo := range parentPaths {
			if parentPathInfo.FileID == d.Config().DefaultRoot {
				d.parentPath = stdpath.Join("/", d.parentPath)
			} else {
				d.parentPath = stdpath.Join("/", parentPathInfo.FileName, d.parentPath)
			}
		}
	}
	return nil
}

func (d *Open115) WaitLimit(ctx context.Context) error {
	if d.limiter != nil {
		return d.limiter.Wait(ctx)
	}
	return nil
}

func (d *Open115) Drop(ctx context.Context) error {
	return nil
}

func (d *Open115) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	var res []model.Obj
	pageSize := int64(d.PageSize)
	offset := int64(0)
	for {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		resp, err := d.client.GetFiles(ctx, &sdk.GetFilesReq{
			CID:    dir.GetID(),
			Limit:  pageSize,
			Offset: offset,
			ASC:    d.Addition.OrderDirection == "asc",
			O:      d.Addition.OrderBy,
			// Cur:     1,
			ShowDir: true,
		})
		if err != nil {
			return nil, err
		}
		// 115 can report a count larger than the entries it returns (seen right after an
		// upload); every later page is then empty and paging would never end.
		if len(resp.Data) == 0 && len(res) < int(resp.Count) {
			log.Warnf("115 open: %s cid=%s returned no entries at offset %d, count %d, listed %d",
				apiEndpoint(sdk.ApiFsGetFiles), dir.GetID(), offset, resp.Count, len(res))
			return nil, fmt.Errorf("115 open: listing %s stopped at offset %d of %d entries", dir.GetID(), offset, resp.Count)
		}
		res = append(res, utils.MustSliceConvert(resp.Data, func(src sdk.GetFilesResp_File) model.Obj {
			obj := Obj(src)
			return &obj
		})...)
		if len(res) >= int(resp.Count) {
			break
		}
		offset += pageSize
	}
	return res, nil
}

func (d *Open115) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	var ua string
	if args.Header != nil {
		ua = args.Header.Get("User-Agent")
	}
	if ua == "" {
		ua = base.UserAgent
	}
	obj, ok := file.(*Obj)
	if !ok {
		return nil, fmt.Errorf("can't convert obj")
	}
	pc := obj.Pc
	resp, err := d.client.DownURL(ctx, pc, ua)
	if err != nil {
		return nil, err
	}
	u, ok := resp[obj.GetID()]
	if !ok {
		return nil, fmt.Errorf("can't get link")
	}
	return &model.Link{
		URL: u.URL.URL,
		Header: http.Header{
			"User-Agent": []string{ua},
		},
	}, nil
}

func (d *Open115) Get(ctx context.Context, path string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	path = stdpath.Join(d.parentPath, path)
	resp, err := d.client.GetFolderInfoByPath(ctx, path)
	if err != nil {
		// SDK-level "object not found" (empty array response from API)
		if errors.Is(err, sdk.ErrObjectNotFound) {
			return d.getFromParent(ctx, path, "")
		}
		// API-level error response (State=false), treat as not found
		// since this is a path-lookup that can't resolve the target
		var apiErr *sdk.Error
		if errors.As(err, &apiErr) {
			return nil, errs.ObjectNotFound
		}
		return nil, err
	}
	// Handle null/empty response (e.g., API returns null data for non-existent path)
	if resp.FileID == "" {
		return nil, errs.ObjectNotFound
	}
	obj := &Obj{
		Fid:  resp.FileID,
		Fn:   resp.FileName,
		Fc:   resp.FileCategory,
		Sha1: resp.Sha1,
		Pc:   resp.PickCode,
		FS:   resp.SizeByte,
		Upt:  parseTime(resp.UTime),
		UpPt: parseTime(resp.PTime),
	}
	if !obj.IsDir() && obj.ModTime().Unix() <= 0 {
		listed, err := d.getFromParentRetrying(ctx, path, obj.GetID())
		if err == nil {
			return listed, nil
		}
		if !errs.IsObjectNotFound(err) {
			return nil, err
		}
		// The path lookup proved the file exists; incomplete metadata is better than
		// reporting a file that was just uploaded as missing.
		return obj, nil
	}
	return obj, nil
}

// parentListRetryDelays: right after an upload, 115 can answer the path lookup with
// incomplete metadata while the parent listing does not show the file yet (#2788).
var parentListRetryDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}

func (d *Open115) getFromParentRetrying(ctx context.Context, path, id string) (model.Obj, error) {
	for attempt := 0; ; attempt++ {
		obj, err := d.getFromParent(ctx, path, id)
		if err == nil || !errs.IsObjectNotFound(err) || attempt >= len(parentListRetryDelays) {
			return obj, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(parentListRetryDelays[attempt]):
		}
	}
}

func (d *Open115) getFromParent(ctx context.Context, path, id string) (model.Obj, error) {
	path = stdpath.Clean(path)
	parent, name := stdpath.Split(path)
	parent = stdpath.Clean(parent)
	parentID := d.GetRootId()
	if stdpath.Clean(parent) != stdpath.Clean(d.parentPath) {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		parentInfo, err := d.client.GetFolderInfoByPath(ctx, parent)
		if err != nil {
			if !errors.Is(err, sdk.ErrObjectNotFound) {
				return nil, err
			}
			parentObj, err := d.getFromParent(ctx, parent, "")
			if err != nil {
				return nil, err
			}
			parentID = parentObj.GetID()
		} else {
			parentID = parentInfo.FileID
		}
	}
	files, err := d.List(ctx, &Obj{Fid: parentID, Fc: "0"}, model.ListArgs{})
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if (id != "" && file.GetID() == id) || (id == "" && file.GetName() == name) {
			return file, nil
		}
	}
	return nil, errs.ObjectNotFound
}

func (d *Open115) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	resp, err := d.client.Mkdir(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, err
	}
	return &Obj{
		Fid:  resp.FileID,
		Pid:  parentDir.GetID(),
		Fn:   dirName,
		Fc:   "0",
		Upt:  time.Now().Unix(),
		Uet:  time.Now().Unix(),
		UpPt: time.Now().Unix(),
	}, nil
}

func (d *Open115) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.client.Move(ctx, &sdk.MoveReq{
		FileIDs: srcObj.GetID(),
		ToCid:   dstDir.GetID(),
	})
	return err
}

func (d *Open115) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	_, err := d.client.UpdateFile(ctx, &sdk.UpdateFileReq{
		FileID:   srcObj.GetID(),
		FileName: newName,
	})
	if err != nil {
		return nil, err
	}
	obj, ok := srcObj.(*Obj)
	if ok {
		obj.Fn = newName
		return srcObj, nil
	}
	return nil, nil
}

func (d *Open115) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.client.Copy(ctx, &sdk.CopyReq{
		PID:     dstDir.GetID(),
		FileID:  srcObj.GetID(),
		NoDupli: "1",
	})
	return err
}

func (d *Open115) Remove(ctx context.Context, obj model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_obj, ok := obj.(*Obj)
	if !ok {
		return fmt.Errorf("can't convert obj")
	}
	_, err := d.client.DelFile(ctx, &sdk.DelFileReq{
		FileIDs:  _obj.GetID(),
		ParentID: _obj.Pid,
	})
	if err != nil {
		return err
	}
	return nil
}

// Put replaces an existing file of the same name: the 115 upload API has no overwrite option.
// The old file is renamed aside first, then deleted by ID once the upload succeeds, or renamed
// back if it fails. It is never looked up by its temporary name, because 115 rewrites the
// extension of a renamed file to the old one ("a.txt" -> "a.tmp" gives "a.txt").
func (d *Open115) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	exist := file.GetExist()
	if exist == nil || exist.IsDir() {
		return d.upload(ctx, dstDir, file, up)
	}
	old := unwrapObj(exist)
	if old == nil {
		return fmt.Errorf("cannot replace existing %s: unexpected object type %T", exist.GetName(), exist)
	}
	if err := d.renameByID(ctx, old.GetID(), asideName(old)); err != nil {
		return fmt.Errorf("move existing file aside before overwrite: %w", err)
	}
	if err := d.upload(ctx, dstDir, file, up); err != nil {
		if rerr := d.renameByID(context.WithoutCancel(ctx), old.GetID(), old.GetName()); rerr != nil {
			return fmt.Errorf("%w (and restoring the original file %s failed: %v)", err, old.GetName(), rerr)
		}
		return err
	}
	return d.Remove(ctx, old)
}

func unwrapObj(obj model.Obj) *Obj {
	for {
		switch o := obj.(type) {
		case *Obj:
			return o
		case model.ObjUnwrap:
			obj = o.Unwrap()
		default:
			return nil
		}
	}
}

// asideName keeps the old extension so 115 stores the name as given.
func asideName(old *Obj) string {
	name := old.GetName()
	ext := stdpath.Ext(name)
	return strings.TrimSuffix(name, ext) + ".openlist_to_delete_" + old.GetID() + ext
}

// renameByID does not go through Rename, which updates the cached object's name in place.
func (d *Open115) renameByID(ctx context.Context, fileID, name string) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.client.UpdateFile(ctx, &sdk.UpdateFileReq{FileID: fileID, FileName: name})
	return err
}

func (d *Open115) upload(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	err := d.WaitLimit(ctx)
	if err != nil {
		return err
	}
	sha1 := file.GetHash().GetHash(utils.SHA1)
	if len(sha1) != utils.SHA1.Width {
		_, sha1, err = stream.CacheFullAndHash(file, &up, utils.SHA1)
		if err != nil {
			return err
		}
	}
	const PreHashSize int64 = 128 * utils.KB
	hashSize := PreHashSize
	if file.GetSize() < PreHashSize {
		hashSize = file.GetSize()
	}
	reader, err := file.RangeRead(http_range.Range{Start: 0, Length: hashSize})
	if err != nil {
		return err
	}
	sha1128k, err := utils.HashReader(utils.SHA1, reader)
	if err != nil {
		return err
	}
	// 1. Init
	resp, err := d.client.UploadInit(ctx, &sdk.UploadInitReq{
		FileName: file.GetName(),
		FileSize: file.GetSize(),
		Target:   dstDir.GetID(),
		FileID:   strings.ToUpper(sha1),
		PreID:    strings.ToUpper(sha1128k),
	})
	if err != nil {
		return err
	}
	if resp.Status == 2 {
		up(100)
		return nil
	}
	// 2. two way verify
	if utils.SliceContains([]int{6, 7, 8}, resp.Status) {
		signCheck := strings.Split(resp.SignCheck, "-") //"sign_check": "2392148-2392298" 取2392148-2392298之间的内容(包含2392148、2392298)的sha1
		start, err := strconv.ParseInt(signCheck[0], 10, 64)
		if err != nil {
			return err
		}
		end, err := strconv.ParseInt(signCheck[1], 10, 64)
		if err != nil {
			return err
		}
		reader, err = file.RangeRead(http_range.Range{Start: start, Length: end - start + 1})
		if err != nil {
			return err
		}
		signVal, err := utils.HashReader(utils.SHA1, reader)
		if err != nil {
			return err
		}
		resp, err = d.client.UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
			SignKey:  resp.SignKey,
			SignVal:  strings.ToUpper(signVal),
		})
		if err != nil {
			return err
		}
		if resp.Status == 2 {
			up(100)
			return nil
		}
	}
	// 3. get upload token
	tokenResp, err := d.client.UploadGetToken(ctx)
	if err != nil {
		return err
	}
	// 4. upload
	err = d.multpartUpload(ctx, file, up, tokenResp, resp)
	if isCallbackFailed(err) {
		return d.confirmUploaded(ctx, dstDir, file.GetName(), file.GetSize(), sha1, err)
	}
	return err
}

func (d *Open115) OfflineDownload(ctx context.Context, uris []string, dstDir model.Obj) ([]string, error) {
	return d.client.AddOfflineTaskURIs(ctx, uris, dstDir.GetID())
}

func (d *Open115) DeleteOfflineTask(ctx context.Context, infoHash string, deleteFiles bool) error {
	return d.client.DeleteOfflineTask(ctx, infoHash, deleteFiles)
}

func (d *Open115) OfflineList(ctx context.Context) (*sdk.OfflineTaskListResp, error) {
	resp, err := d.client.OfflineTaskList(ctx, 1)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (d *Open115) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	userInfo, err := d.client.UserInfo(ctx)
	if err != nil {
		return nil, err
	}
	total, err := ParseInt64(userInfo.RtSpaceInfo.AllTotal.Size)
	if err != nil {
		return nil, err
	}
	used, err := ParseInt64(userInfo.RtSpaceInfo.AllUse.Size)
	if err != nil {
		return nil, err
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  used,
		},
	}, nil
}

// func (d *Open115) GetArchiveMeta(ctx context.Context, obj model.Obj, args model.ArchiveArgs) (model.ArchiveMeta, error) {
// 	// TODO get archive file meta-info, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ListArchive(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) ([]model.Obj, error) {
// 	// TODO list args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) Extract(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) (*model.Link, error) {
// 	// TODO return link of file args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ArchiveDecompress(ctx context.Context, srcObj, dstDir model.Obj, args model.ArchiveDecompressArgs) ([]model.Obj, error) {
// 	// TODO extract args.InnerPath path in the archive srcObj to the dstDir location, optional
// 	// a folder with the same name as the archive file needs to be created to store the extracted results if args.PutIntoNewDir
// 	// return errs.NotImplement to use an internal archive tool
// 	return nil, errs.NotImplement
// }

//func (d *Template) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
//	return nil, errs.NotSupport
//}

var _ driver.Driver = (*Open115)(nil)
