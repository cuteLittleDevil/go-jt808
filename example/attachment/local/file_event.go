package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cuteLittleDevil/go-jt808/attachment"
	"github.com/cuteLittleDevil/go-jt808/protocol/model"
)

type meFileEvent struct {
	file *os.File
	once sync.Once
}

func (f *meFileEvent) OnEvent(progress *attachment.PackageProgress) {
	f.once.Do(func() {
		f.file, _ = os.OpenFile("file.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, os.ModePerm)
	})
	str := fmt.Sprintf("当前进度: [%s] ", progress.ProgressStage.String())
	defer func() {
		fmt.Println(str)
		if f.file != nil {
			_, _ = f.file.WriteString(str + "\n")
			_ = f.file.Sync()
		}
	}()
	extension := progress.ExtensionFields
	switch progress.ProgressStage {
	case attachment.ProgressStageInit:
		var t0x1210 model.T0x1210
		_ = t0x1210.Parse(extension.RecentTerminalMessage)
		str += strings.Join([]string{
			t0x1210.String(),
			fmt.Sprintf("\t平台回复的 [%x]", extension.RecentPlatformData),
			"\n",
		}, "\n")
	case attachment.ProgressStageStart:
		var t0x1211 model.T0x1211
		_ = t0x1211.Parse(extension.RecentTerminalMessage)
		str += strings.Join([]string{
			t0x1211.String(),
			fmt.Sprintf("\t平台回复的 [%x]", extension.RecentPlatformData),
			"",
		}, "\n")
	case attachment.ProgressStageStreamData:
		curPack := extension.CurrentPackage
		str += fmt.Sprintf(" 文件传输中[%s] 进度[%d/%d] 偏移[%d]", curPack.FileName,
			curPack.CurrentSize, curPack.FileSize, curPack.Offset)
	case attachment.ProgressStageSupplementary:
		curPack := extension.CurrentPackage
		str += fmt.Sprintf(" 文件补传传输中[%s] 进度[%d/%d] 偏移[%d]", curPack.FileName,
			curPack.CurrentSize, curPack.FileSize, curPack.Offset)
	case attachment.ProgressStageStreamDataComplete:
		str += " 目前传输文件整体进度:\n"
		for name, v := range progress.Record {
			str += fmt.Sprintf("name=[%s] progress=[%d/%d]\n", name, v.CurrentSize, v.FileSize)
		}
	case attachment.ProgressStageComplete:
		var t0x1212 model.T0x1212
		_ = t0x1212.Parse(extension.RecentTerminalMessage)
		curPack := extension.CurrentPackage
		str += strings.Join([]string{
			t0x1212.String(),
			fmt.Sprintf("本次上传的文件[%s] [%d/%d]", // 放这里保存文件也行
				curPack.FileName, curPack.CurrentSize, curPack.FileSize),
			fmt.Sprintf("\t平台回复的 [%x]", extension.RecentPlatformData),
			"",
		}, "\n")
	case attachment.ProgressStageFailQuit:
		str += fmt.Sprintf(" 文件传输异常 [%v]", extension.Err)
	case attachment.ProgressStageSuccessQuit:
		phone := progress.ExtensionFields.TerminalPhoneNo
		str += fmt.Sprintf(" 文件传输成功 开始保存 保存数量[%d]\n", len(progress.Record))
		for name, pack := range progress.Record {
			dir, savePath, err := safeSavePath(".", phone, name)
			if err == nil {
				if err = os.MkdirAll(dir, os.ModePerm); err == nil {
					err = os.WriteFile(savePath, pack.StreamBody, os.ModePerm)
				}
			}
			str += fmt.Sprintf("保存文件[%s] 文件大小[%d byte] 保存情况[%v]\n",
				savePath, len(pack.StreamBody), err)
		}
	case attachment.ProgressStageUnexpectedExit:
		str += fmt.Sprintf(" ip=[%s] 未知错误=[%v] data=[%x]",
			extension.Debug.RemoteAddr, extension.Debug.NetErr, extension.Debug.HistoryData)
	default:
	}
}

func safeSavePath(root, phone, name string) (dir string, savePath string, err error) {
	if !isSafePathSegment(phone) || !isSafePathSegment(name) {
		return "", "", fmt.Errorf("unsafe save path: phone=%q name=%q", phone, name)
	}
	dir = filepath.Join(root, phone)
	savePath = filepath.Join(dir, name)
	return dir, savePath, nil
}

func isSafePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, "/\\\x00") {
		return false
	}
	return filepath.Base(s) == s
}
