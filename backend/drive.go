package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"baknusdrive/models"

	"log"
	"time"

	"github.com/gin-gonic/gin"
)

type CreateFolderReq struct {
	Name     string `json:"name" binding:"required"`
	ParentID *uint  `json:"parent_id"` // Optional
	DeviceID *uint  `json:"device_id"` // Optional (for computer sync)
}

func CreateFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var req CreateFolderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	if req.ParentID != nil {
		var parentFolder models.Folder
		if err := DB.Where("id = ?", *req.ParentID).First(&parentFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Parent folder not found"})
			return
		}
		if parentFolder.UserID != userID && !HasAccessToFolder(userID, *req.ParentID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "You do not have permission to create folders here"})
			return
		}
	}

	folder := models.Folder{
		Name:     GetUniqueFolderName(userID, req.ParentID, req.Name),
		ParentID: req.ParentID,
		UserID:   userID,
		DeviceID: req.DeviceID,
	}

	if err := DB.Create(&folder).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create folder"})
		return
	}

	// Send email notification (non-blocking)
	var user models.User
	if err := DB.Where("id = ?", userID).First(&user).Error; err == nil {
		bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Folder baru Anda dengan nama <b>%s</b> telah berhasil dibuat di BaknusDrive.</p><p>Terima kasih.</p>", user.FullName, folder.Name)
		sendEmailNotification(user.Email, "[BaknusDrive] Folder Baru Berhasil Dibuat", "Folder Dibuat", bodyHTML)
	}

	c.JSON(http.StatusOK, folder)
}

func CheckFolderAccess(userID string, folderID uint) (bool, bool) {
	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		return false, false
	}

	// Admin has access to all folders
	if strings.ToLower(currentUser.Role) == "admin" {
		return true, false
	}

	currentFolderID := &folderID
	for currentFolderID != nil {
		// 1. Check if user is the receiver of a share (case-insensitive to match ListSharedWithMe)
		var share models.Share
		if err := DB.Where("folder_id = ? AND (LOWER(shared_with) = LOWER(?) OR LOWER(shared_with) = LOWER(?) OR LOWER(shared_with) = LOWER(?))", *currentFolderID, currentUser.Email, "ROLE:"+currentUser.Role, "CLASS:"+currentUser.Class).First(&share).Error; err == nil {
			if share.IsBlindDrop {
				// If the target folder is a subfolder of this blind drop (folderID != *currentFolderID),
				// only the creator of the target folder or the share creator (share.SharedBy) is allowed access.
				if folderID != *currentFolderID {
					var targetFolder models.Folder
					if err2 := DB.Where("id = ?", folderID).First(&targetFolder).Error; err2 == nil {
						if targetFolder.UserID == userID || share.SharedBy == userID {
							return true, true
						}
					}
					return false, false
				}
			}
			return true, share.IsBlindDrop
		}

		// 2. Check if user is the creator (sender) of a share
		var ownerShare models.Share
		if err := DB.Where("folder_id = ? AND LOWER(shared_by) = LOWER(?)", *currentFolderID, userID).First(&ownerShare).Error; err == nil {
			return true, ownerShare.IsBlindDrop
		}

		var folder models.Folder
		if err := DB.Where("id = ?", *currentFolderID).First(&folder).Error; err != nil || folder.ParentID == nil {
			break
		}
		currentFolderID = folder.ParentID
	}
	return false, false
}

func HasAccessToFolder(userID string, folderID uint) bool {
	hasAccess, _ := CheckFolderAccess(userID, folderID)
	return hasAccess
}

func resolveOwnerRole(userID string, currentRole string) string {
	if currentRole != "" {
		return currentRole
	}
	var u models.User
	if err := DB.Where("LOWER(id) = LOWER(?)", userID).First(&u).Error; err == nil {
		return u.Role
	}
	return ""
}

func getIsSpecial(userID string, preloadedUser models.User) bool {
	if preloadedUser.ID != "" {
		return strings.ToLower(preloadedUser.Role) == "admin" || preloadedUser.AllowedSpecialShare
	}
	var u models.User
	if err := DB.Where("LOWER(id) = LOWER(?)", userID).First(&u).Error; err == nil {
		return strings.ToLower(u.Role) == "admin" || u.AllowedSpecialShare
	}
	return false
}

func ListDrive(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	deviceIDStr := c.Query("device_id")
	parentIDStr := c.Query("parent_id")

	var folders []models.Folder
	var files []models.File

	if parentIDStr != "" && parentIDStr != "null" {
		parentID, err := strconv.Atoi(parentIDStr)
		if err == nil {
			pid := uint(parentID)

			// Verify ownership OR recursive shared access
			var parentFolder models.Folder
			if err := DB.Where("id = ?", pid).First(&parentFolder).Error; err == nil {
				hasAccess, isBlindDrop := CheckFolderAccess(userID, pid)
				if parentFolder.UserID == userID || hasAccess {
					folderQuery := DB.Preload("User").Where("parent_id = ?", pid)
					fileQuery := DB.Preload("User").Where("folder_id = ?", pid)

					isShareCreator := false
					currentFolderID := &pid
					for currentFolderID != nil {
						var share models.Share
						if err := DB.Where("folder_id = ? AND LOWER(shared_by) = LOWER(?)", *currentFolderID, userID).First(&share).Error; err == nil {
							isShareCreator = true
							break
						}
						var folder models.Folder
						if err := DB.Where("id = ?", *currentFolderID).First(&folder).Error; err != nil || folder.ParentID == nil {
							break
						}
						currentFolderID = folder.ParentID
					}

					if isBlindDrop && parentFolder.UserID != userID && !isShareCreator {
						folderQuery = folderQuery.Where("user_id = ?", userID)
						fileQuery = fileQuery.Where("user_id = ?", userID)
					}

					folderQuery.Find(&folders)
					fileQuery.Find(&files)
				} else {
					c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
					return
				}
			} else {
				c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
				return
			}
		}
	} else if deviceIDStr != "" && deviceIDStr != "null" {
		deviceID, err := strconv.Atoi(deviceIDStr)
		if err == nil {
			did := uint(deviceID)
			DB.Preload("User").Where("user_id = ? AND device_id = ? AND parent_id IS NULL", userID, did).Find(&folders)
			DB.Preload("User").Where("user_id = ? AND device_id = ? AND folder_id IS NULL", userID, did).Find(&files)
		}
	} else {
		DB.Preload("User").Where("user_id = ? AND parent_id IS NULL AND device_id IS NULL", userID).Find(&folders)
		DB.Preload("User").Where("user_id = ? AND folder_id IS NULL AND device_id IS NULL", userID).Find(&files)
	}

	var currentUser models.User
	DB.Where("id = ?", userID).First(&currentUser)

	for i := range folders {
		if folders[i].UserID != userID {
			folders[i].OwnerName = folders[i].User.FullName
		}
		folders[i].OwnerRole = resolveOwnerRole(folders[i].UserID, folders[i].User.Role)
		folders[i].IsSpecial = getIsSpecial(folders[i].UserID, folders[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("folder_id = ?", folders[i].ID).Count(&count)
		folders[i].IsShared = count > 0
		folders[i].CanEdit, folders[i].CanDownload = GetItemPermissions(currentUser, folders[i].UserID, &folders[i].ID, nil)
		folders[i].Contributors = GetFolderContributors(folders[i].ID)
	}
	for i := range files {
		if files[i].UserID != userID {
			files[i].OwnerName = files[i].User.FullName
		}
		files[i].OwnerRole = resolveOwnerRole(files[i].UserID, files[i].User.Role)
		files[i].IsSpecial = getIsSpecial(files[i].UserID, files[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("file_id = ?", files[i].ID).Count(&count)
		files[i].IsShared = count > 0
		files[i].CanEdit, files[i].CanDownload = GetItemPermissions(currentUser, files[i].UserID, files[i].FolderID, &files[i].ID)
	}

	c.JSON(http.StatusOK, gin.H{
		"folders": folders,
		"files":   files,
	})
}

func UploadChunk(c *gin.Context) {
	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No chunk uploaded"})
		return
	}

	uploadID := c.PostForm("upload_id")
	chunkIndex := c.PostForm("chunk_index")

	if uploadID == "" || chunkIndex == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing chunk parameters"})
		return
	}

	tempDir := filepath.Join("storage", "temp", uploadID)
	os.MkdirAll(tempDir, os.ModePerm)

	savePath := filepath.Join(tempDir, chunkIndex)
	if err := c.SaveUploadedFile(fileHeader, savePath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save chunk"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Chunk uploaded"})
}

type UploadCompleteReq struct {
	UploadID   string `json:"upload_id"`
	FileName   string `json:"file_name"`
	TotalChunks int   `json:"total_chunks"`
	TotalSize  int64  `json:"total_size"`
	FolderID   *uint  `json:"folder_id"`
	DeviceID   *uint  `json:"device_id"`
}

func UploadComplete(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	var req UploadCompleteReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid payload"})
		return
	}

	if req.FolderID != nil {
		var parentFolder models.Folder
		if err := DB.Where("id = ?", *req.FolderID).First(&parentFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if parentFolder.UserID != userID && !HasAccessToFolder(userID, *req.FolderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "You do not have permission to upload files here"})
			return
		}
	}

	// Verify Quota
	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "User not found"})
		return
	}

	var totalSize int64
	DB.Model(&models.File{}).Where("user_id = ?", userID).Select("COALESCE(SUM(size), 0)").Scan(&totalSize)

	// Check existing for overwrite
	var oldFile models.File
	query := DB.Where("name = ? AND user_id = ?", req.FileName, userID)
	if req.FolderID != nil {
		query = query.Where("folder_id = ?", *req.FolderID)
	} else {
		query = query.Where("folder_id IS NULL")
	}

	exists := query.First(&oldFile).Error == nil

	sizeDiff := req.TotalSize
	if exists {
		sizeDiff -= oldFile.Size
	}

	if totalSize+sizeDiff > currentUser.Quota {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Kapasitas penyimpanan Anda sudah penuh."})
		return
	}

	// Merge chunks
	userStoragePath := filepath.Join("storage", userID)
	os.MkdirAll(userStoragePath, os.ModePerm)

	safeFilename := fmt.Sprintf("%d_%s", time.Now().UnixNano(), req.FileName)
	finalPath := filepath.Join(userStoragePath, safeFilename)

	out, err := os.Create(finalPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create final file"})
		return
	}
	defer out.Close()

	tempDir := filepath.Join("storage", "temp", req.UploadID)
	for i := 0; i < req.TotalChunks; i++ {
		chunkPath := filepath.Join(tempDir, strconv.Itoa(i))
		in, err := os.Open(chunkPath)
		if err != nil {
			os.Remove(finalPath)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Missing chunk data"})
			return
		}
		io.Copy(out, in)
		in.Close()
	}
	out.Close()
	os.RemoveAll(tempDir) // Cleanup temp chunks

	mimeType := "application/octet-stream"

	if exists {
		os.Remove(oldFile.Path)
		oldFile.Size = req.TotalSize
		oldFile.Path = finalPath
		oldFile.MimeType = mimeType
		oldFile.DeviceID = req.DeviceID
		if err := DB.Save(&oldFile).Error; err != nil {
			os.Remove(finalPath) // rollback
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update metadata"})
			return
		}
		DB.Model(&currentUser).Update("used_space", totalSize+sizeDiff)

		// Send email notification (non-blocking)
		bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Berkas Anda dengan nama <b>%s</b> (%d bytes) telah berhasil diupload ke BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, req.FileName, req.TotalSize)
		sendEmailNotification(currentUser.Email, "[BaknusDrive] Berkas Berhasil Diupload", "Berkas Diupload", bodyHTML)

		c.JSON(http.StatusOK, oldFile)
	} else {
		fileRecord := models.File{
			Name:     req.FileName,
			MimeType: mimeType,
			Size:     req.TotalSize,
			Path:     finalPath,
			FolderID: req.FolderID,
			UserID:   userID,
			DeviceID: req.DeviceID,
		}
		if err := DB.Create(&fileRecord).Error; err != nil {
			os.Remove(finalPath) // rollback
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save metadata"})
			return
		}
		DB.Model(&currentUser).Update("used_space", totalSize+req.TotalSize)

		// Send email notification (non-blocking)
		bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Berkas Anda dengan nama <b>%s</b> (%d bytes) telah berhasil diupload ke BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, req.FileName, req.TotalSize)
		sendEmailNotification(currentUser.Email, "[BaknusDrive] Berkas Berhasil Diupload", "Berkas Diupload", bodyHTML)

		c.JSON(http.StatusOK, fileRecord)
	}
}

func UploadFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No file uploaded"})
		return
	}

	parentIDStr := c.PostForm("folder_id")
	deviceIDStr := c.PostForm("device_id")

	var folderID *uint
	if parentIDStr != "" && parentIDStr != "null" {
		pid, err := strconv.Atoi(parentIDStr)
		if err == nil {
			val := uint(pid)
			folderID = &val
		}
	}

	var deviceID *uint
	if deviceIDStr != "" && deviceIDStr != "null" {
		did, err := strconv.Atoi(deviceIDStr)
		if err == nil {
			val := uint(did)
			deviceID = &val
		}
	}

	if folderID != nil {
		var parentFolder models.Folder
		if err := DB.Where("id = ?", *folderID).First(&parentFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if parentFolder.UserID != userID && !HasAccessToFolder(userID, *folderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "You do not have permission to upload files here"})
			return
		}
	}

	// Overwrite logic: if a file with the same name exists in same folder, replace it.
	var oldFile models.File
	query := DB.Where("name = ? AND user_id = ?", fileHeader.Filename, userID)
	if folderID != nil {
		query = query.Where("folder_id = ?", *folderID)
	} else {
		query = query.Where("folder_id IS NULL")
	}

	exists := query.First(&oldFile).Error == nil

	// Verify Quota
	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "User not found"})
		return
	}

	var totalSize int64
	DB.Model(&models.File{}).Where("user_id = ?", userID).Select("COALESCE(SUM(size), 0)").Scan(&totalSize)

	sizeDiff := fileHeader.Size
	if exists {
		sizeDiff -= oldFile.Size
	}

	if totalSize+sizeDiff > currentUser.Quota {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Kapasitas penyimpanan Anda sudah penuh."})
		return
	}

	// Create physical directory for user if it doesn't exist
	userStoragePath := filepath.Join("storage", userID)
	os.MkdirAll(userStoragePath, os.ModePerm)

	// Generate safe filename to avoid conflicts (but consistent if overwriting)
	safeFilename := fmt.Sprintf("%d_%s", time.Now().UnixNano(), fileHeader.Filename)
	savePath := filepath.Join(userStoragePath, safeFilename)

	if err := c.SaveUploadedFile(fileHeader, savePath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save physical file"})
		return
	}

	mimeType := fileHeader.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	if exists {
		// Remove old physical file
		os.Remove(oldFile.Path)
		// Update record
		oldFile.Size = fileHeader.Size
		oldFile.Path = savePath
		oldFile.MimeType = mimeType
		oldFile.DeviceID = deviceID
		if err := DB.Save(&oldFile).Error; err != nil {
			os.Remove(savePath) // rollback
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update file metadata"})
			return
		}
		// Update UsedSpace
		DB.Model(&currentUser).Update("used_space", totalSize+sizeDiff)
		
		// Send email notification (non-blocking)
		bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Berkas Anda dengan nama <b>%s</b> (%d bytes) telah berhasil diupload ke BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, fileHeader.Filename, fileHeader.Size)
		sendEmailNotification(currentUser.Email, "[BaknusDrive] Berkas Berhasil Diupload", "Berkas Diupload", bodyHTML)

		c.JSON(http.StatusOK, oldFile)
	} else {
		fileRecord := models.File{
			Name:     fileHeader.Filename,
			MimeType: mimeType,
			Size:     fileHeader.Size,
			Path:     savePath,
			FolderID: folderID,
			UserID:   userID,
			DeviceID: deviceID,
		}
		if err := DB.Create(&fileRecord).Error; err != nil {
			os.Remove(savePath) // rollback
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save file metadata"})
			return
		}
		// Update UsedSpace
		DB.Model(&currentUser).Update("used_space", totalSize+fileHeader.Size)

		// Send email notification (non-blocking)
		bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Berkas Anda dengan nama <b>%s</b> (%d bytes) telah berhasil diupload ke BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, fileHeader.Filename, fileHeader.Size)
		sendEmailNotification(currentUser.Email, "[BaknusDrive] Berkas Berhasil Diupload", "Berkas Diupload", bodyHTML)

		c.JSON(http.StatusOK, fileRecord)
	}
}

func DownloadFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var file models.File
	var currentUser models.User
	DB.Where("id = ?", userID).First(&currentUser)
	isAdmin := strings.ToLower(currentUser.Role) == "admin"

	if isAdmin {
		if err := DB.Where("id = ?", fileID).First(&file).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
			return
		}
		goto proceedDownload
	}

	if err := DB.Where("id = ? AND user_id = ?", fileID, userID).First(&file).Error; err != nil {
		// If not owner, check if the file is shared with the user
		var currentUser models.User
		if errUser := DB.Where("id = ?", userID).First(&currentUser).Error; errUser == nil {
			var share models.Share
			if errShare := DB.Where("file_id = ? AND (shared_with = ? OR shared_with = ? OR shared_with = ?)", fileID, currentUser.Email, "ROLE:"+currentUser.Role, "CLASS:"+currentUser.Class).First(&share).Error; errShare == nil {
				// File is directly shared
				if errSharedItem := DB.Where("id = ?", fileID).First(&file).Error; errSharedItem == nil {
					if share.CanDownload != nil && *share.CanDownload {
						goto proceedDownload
					}
				}
			} else {
				// File might be inside a shared folder, evaluate its parent
				if errFileDetails := DB.Where("id = ?", fileID).First(&file).Error; errFileDetails == nil && file.FolderID != nil {
					hasAccess, isBlindDrop := CheckFolderAccess(userID, *file.FolderID)
					if hasAccess {
						if isBlindDrop {
							// If it's a blind drop, only the file creator or the share owner who shared the folder can access it.
							var parentShare models.Share
							currentFolderID := file.FolderID
							for currentFolderID != nil {
								if errShare := DB.Where("folder_id = ? AND (shared_with = ? OR shared_with = ? OR shared_with = ?)", *currentFolderID, currentUser.Email, "ROLE:"+currentUser.Role, "CLASS:"+currentUser.Class).First(&parentShare).Error; errShare == nil {
									break
								}
								var fld models.Folder
								if errFld := DB.Where("id = ?", *currentFolderID).First(&fld).Error; errFld != nil || fld.ParentID == nil {
									break
								}
								currentFolderID = fld.ParentID
							}
							if file.UserID == userID || parentShare.SharedBy == userID {
								_, canDownload := GetItemPermissions(currentUser, file.UserID, file.FolderID, &file.ID)
								if canDownload {
									goto proceedDownload
								}
							}
						} else {
							_, canDownload := GetItemPermissions(currentUser, file.UserID, file.FolderID, &file.ID)
							if canDownload {
								goto proceedDownload
							}
						}
					}
				}
			}
		}

		c.JSON(http.StatusForbidden, gin.H{"error": "File not found or download is disabled for this file"})
		return
	}

proceedDownload:
	c.Header("Content-Disposition", "inline; filename=\""+file.Name+"\"")
	c.File(file.Path)
}

func addFilesToZip(zipWriter *zip.Writer, folderID uint, currentPath string) error {
	var files []models.File
	if err := DB.Where("folder_id = ?", folderID).Find(&files).Error; err == nil {
		for _, file := range files {
			f, err := os.Open(file.Path)
			if err != nil {
				continue
			}

			w, err := zipWriter.Create(filepath.Join(currentPath, file.Name))
			if err != nil {
				f.Close()
				continue
			}
			io.Copy(w, f)
			f.Close()
		}
	}

	var subFolders []models.Folder
	if err := DB.Where("parent_id = ?", folderID).Find(&subFolders).Error; err == nil {
		for _, subFolder := range subFolders {
			subFolderPath := filepath.Join(currentPath, subFolder.Name)
			// Add empty folder entry
			zipWriter.Create(subFolderPath + "/")
			addFilesToZip(zipWriter, subFolder.ID, subFolderPath)
		}
	}
	return nil
}

func DownloadFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderIDStr := c.Param("id")

	folderID, err := strconv.Atoi(folderIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid folder ID"})
		return
	}

	fid := uint(folderID)
	var folder models.Folder
	if err := DB.Where("id = ?", fid).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	// Verify access
	if folder.UserID != userID {
		if !HasAccessToFolder(userID, fid) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}
		var currentUser models.User
		DB.Where("id = ?", userID).First(&currentUser)
		_, canDownload := GetItemPermissions(currentUser, folder.UserID, &fid, nil)
		if !canDownload {
			c.JSON(http.StatusForbidden, gin.H{"error": "Download is disabled for this shared folder"})
			return
		}
	}

	// Set headers for zip stream
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s.zip\"", folder.Name))
	c.Header("Content-Type", "application/zip")

	zipWriter := zip.NewWriter(c.Writer)

	// Ensure the parent directory itself acts as root or its contents act as root.
	// We will package the contents of the folder into the root of the zip.
	addFilesToZip(zipWriter, fid, "")

	if err := zipWriter.Close(); err != nil {
		log.Printf("Error closing zip writer: %v", err)
	}
}

func DeleteFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	// Get currentUser to check role
	var currentUser models.User
	DB.Where("id = ?", userID).First(&currentUser)
	isAdmin := strings.ToLower(currentUser.Role) == "admin"

	var file models.File
	query := DB.Where("id = ?", fileID)
	if !isAdmin {
		query = query.Where("user_id = ?", userID)
	}

	if err := query.First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found or access denied"})
		return
	}

	if err := DB.Delete(&file).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete file"})
		return
	}

	// Send email notification (non-blocking)
	bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Berkas Anda dengan nama <b>%s</b> telah dihapus dari BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, file.Name)
	sendEmailNotification(currentUser.Email, "[BaknusDrive] Berkas Dihapus", "Berkas Dihapus", bodyHTML)

	c.JSON(http.StatusOK, gin.H{"message": "File deleted successfully"})
}

func GetUniqueFileName(userID string, folderID *uint, name string) string {
	baseName := name
	extension := ""
	extIdx := -1
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			extIdx = i
			break
		}
	}

	if extIdx > 0 {
		baseName = name[:extIdx]
		extension = name[extIdx:]
	}

	finalName := name
	counter := 1
	for {
		var count int64
		query := DB.Model(&models.File{}).Where("name = ? AND user_id = ?", finalName, userID)
		if folderID != nil {
			query = query.Where("folder_id = ?", *folderID)
		} else {
			query = query.Where("folder_id IS NULL")
		}
		query.Count(&count)
		if count == 0 {
			break
		}
		finalName = fmt.Sprintf("%s (%d)%s", baseName, counter, extension)
		counter++
	}
	return finalName
}

func GetUniqueFolderName(userID string, parentID *uint, name string) string {
	finalName := name
	counter := 1
	for {
		var count int64
		query := DB.Model(&models.Folder{}).Where("name = ? AND user_id = ?", finalName, userID)
		if parentID != nil {
			query = query.Where("parent_id = ?", *parentID)
		} else {
			query = query.Where("parent_id IS NULL")
		}
		query.Count(&count)
		if count == 0 {
			break
		}
		finalName = fmt.Sprintf("%s (%d)", name, counter)
		counter++
	}
	return finalName
}

func ToggleFileStar(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var file models.File
	if err := DB.Where("id = ? AND user_id = ?", fileID, userID).First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	file.IsStarred = !file.IsStarred
	if err := DB.Save(&file).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update star status"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Status updated", "is_starred": file.IsStarred})
}

func ToggleFolderStar(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderID := c.Param("id")

	var folder models.Folder
	if err := DB.Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	folder.IsStarred = !folder.IsStarred
	if err := DB.Save(&folder).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update star status"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Status updated", "is_starred": folder.IsStarred})
}

func ListStarred(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var folders []models.Folder
	var files []models.File

	DB.Preload("User").Where("user_id = ? AND is_starred = ?", userID, true).Find(&folders)
	DB.Preload("User").Where("user_id = ? AND is_starred = ?", userID, true).Find(&files)

	for i := range folders {
		if folders[i].UserID != userID {
			folders[i].OwnerName = folders[i].User.FullName
		}
		folders[i].OwnerRole = resolveOwnerRole(folders[i].UserID, folders[i].User.Role)
		folders[i].IsSpecial = getIsSpecial(folders[i].UserID, folders[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("folder_id = ?", folders[i].ID).Count(&count)
		folders[i].IsShared = count > 0
	}
	for i := range files {
		if files[i].UserID != userID {
			files[i].OwnerName = files[i].User.FullName
		}
		files[i].OwnerRole = resolveOwnerRole(files[i].UserID, files[i].User.Role)
		files[i].IsSpecial = getIsSpecial(files[i].UserID, files[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("file_id = ?", files[i].ID).Count(&count)
		files[i].IsShared = count > 0
	}

	c.JSON(http.StatusOK, gin.H{
		"folders": folders,
		"files":   files,
	})
}

func ListRecent(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var files []models.File

	// For recent, we fetch the latest updated files up to 50
	DB.Preload("User").
		Where("user_id = ?", userID).
		Order("updated_at desc").
		Limit(50).
		Find(&files)

	for i := range files {
		if files[i].UserID != userID {
			files[i].OwnerName = files[i].User.FullName
		}
		files[i].OwnerRole = resolveOwnerRole(files[i].UserID, files[i].User.Role)
		files[i].IsSpecial = getIsSpecial(files[i].UserID, files[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("file_id = ?", files[i].ID).Count(&count)
		files[i].IsShared = count > 0
	}

	c.JSON(http.StatusOK, gin.H{
		"folders": []models.Folder{}, // Typically we only show recent files, not folders, but keep format consistent.
		"files":   files,
	})
}

func SearchDrive(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	queryStr := c.Query("q")

	var folders []models.Folder
	var files []models.File

	if queryStr != "" {
		likeQuery := "%" + queryStr + "%"
		// Only search user's own items for now.
		// You could expand to search shared items as well if you join tables, but keeping it simple.
		DB.Preload("User").Where("user_id = ? AND name ILIKE ?", userID, likeQuery).Find(&folders)
		DB.Preload("User").Where("user_id = ? AND name ILIKE ?", userID, likeQuery).Find(&files)
	}

	for i := range folders {
		if folders[i].UserID != userID {
			folders[i].OwnerName = folders[i].User.FullName
		}
		folders[i].OwnerRole = resolveOwnerRole(folders[i].UserID, folders[i].User.Role)
		folders[i].IsSpecial = getIsSpecial(folders[i].UserID, folders[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("folder_id = ?", folders[i].ID).Count(&count)
		folders[i].IsShared = count > 0
		folders[i].Contributors = GetFolderContributors(folders[i].ID)
	}
	for i := range files {
		if files[i].UserID != userID {
			files[i].OwnerName = files[i].User.FullName
		}
		files[i].OwnerRole = resolveOwnerRole(files[i].UserID, files[i].User.Role)
		files[i].IsSpecial = getIsSpecial(files[i].UserID, files[i].User)
		var count int64
		DB.Model(&models.Share{}).Where("file_id = ?", files[i].ID).Count(&count)
		files[i].IsShared = count > 0
	}

	c.JSON(http.StatusOK, gin.H{
		"folders": folders,
		"files":   files,
	})
}

func softDeleteFolderRecursive(folderID uint) {
	var files []models.File
	DB.Where("folder_id = ?", folderID).Find(&files)
	for _, f := range files {
		DB.Delete(&f)
	}

	var subfolders []models.Folder
	DB.Where("parent_id = ?", folderID).Find(&subfolders)
	for _, sf := range subfolders {
		softDeleteFolderRecursive(sf.ID)
		DB.Delete(&sf)
	}
}

func DeleteFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderID := c.Param("id")

	// Get currentUser to check role
	var currentUser models.User
	DB.Where("id = ?", userID).First(&currentUser)
	isAdmin := strings.ToLower(currentUser.Role) == "admin"

	var folder models.Folder
	query := DB.Where("id = ?", folderID)
	if !isAdmin {
		query = query.Where("user_id = ?", userID)
	}

	if err := query.First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found or access denied"})
		return
	}

	if err := DB.Delete(&folder).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete folder"})
		return
	}

	softDeleteFolderRecursive(folder.ID)

	// Send email notification (non-blocking)
	bodyHTML := fmt.Sprintf("<p>Halo <b>%s</b>,</p><p>Folder Anda dengan nama <b>%s</b> telah dihapus dari BaknusDrive.</p><p>Terima kasih.</p>", currentUser.FullName, folder.Name)
	sendEmailNotification(currentUser.Email, "[BaknusDrive] Folder Dihapus", "Folder Dihapus", bodyHTML)

	c.JSON(http.StatusOK, gin.H{"message": "Folder deleted successfully"})
}

type RenameReq struct {
	Name string `json:"name" binding:"required"`
}

func RenameFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var req RenameReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var file models.File
	if err := DB.Where("id = ? AND user_id = ?", fileID, userID).First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	file.Name = GetUniqueFileName(userID, file.FolderID, req.Name)
	if err := DB.Save(&file).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to rename file"})
		return
	}

	c.JSON(http.StatusOK, file)
}

type CopyReq struct {
	TargetFolderID *uint `json:"target_folder_id"` // null means move to root
}

func CopyFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var req CopyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var file models.File
	if err := DB.Where("id = ? AND user_id = ?", fileID, userID).First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	if req.TargetFolderID != nil {
		var targetFolder models.Folder
		if err := DB.Where("id = ?", *req.TargetFolderID).First(&targetFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if targetFolder.UserID != userID && !HasAccessToFolder(userID, *req.TargetFolderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "No access to target folder"})
			return
		}
	}

	// Read old physical file
	sourceFile, err := os.Open(file.Path)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read source file"})
		return
	}
	defer sourceFile.Close()

	// Verify Quota
	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "User not found"})
		return
	}

	var totalSize int64
	DB.Model(&models.File{}).Where("user_id = ?", userID).Select("COALESCE(SUM(size), 0)").Scan(&totalSize)

	if totalSize+file.Size > currentUser.Quota {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Kapasitas penyimpanan Anda sudah penuh."})
		return
	}

	userStoragePath := filepath.Join("storage", userID)
	os.MkdirAll(userStoragePath, os.ModePerm)

	safeFilename := fmt.Sprintf("%d_copy_%s", time.Now().UnixNano(), file.Name)
	savePath := filepath.Join(userStoragePath, safeFilename)

	destFile, err := os.Create(savePath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create copied physical file"})
		return
	}
	defer destFile.Close()

	if _, err := io.Copy(destFile, sourceFile); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to write copied data"})
		return
	}

	// Create new record
	newFile := models.File{
		Name:     GetUniqueFileName(userID, req.TargetFolderID, "Copy of "+file.Name),
		MimeType: file.MimeType,
		Size:     file.Size,
		Path:     savePath,
		FolderID: req.TargetFolderID,
		UserID:   userID,
	}

	if err := DB.Create(&newFile).Error; err != nil {
		os.Remove(savePath)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save copied file metadata"})
		return
	}

	// Update Quota
	DB.Model(&currentUser).Update("used_space", totalSize+file.Size)

	c.JSON(http.StatusOK, newFile)
}

func copyFolderRecursive(userID string, sourceFolderID uint, targetFolderID *uint, newFolderName string, currentSize *int64, quota int64) (uint, error) {
	var originalFolder models.Folder
	if err := DB.Where("id = ? AND user_id = ?", sourceFolderID, userID).First(&originalFolder).Error; err != nil {
		return 0, err
	}

	newFolder := models.Folder{
		Name:     newFolderName,
		ParentID: targetFolderID,
		UserID:   userID,
	}
	if err := DB.Create(&newFolder).Error; err != nil {
		return 0, err
	}

	var files []models.File
	DB.Where("folder_id = ? AND user_id = ?", sourceFolderID, userID).Find(&files)

	userStoragePath := filepath.Join("storage", userID)
	os.MkdirAll(userStoragePath, os.ModePerm)

	for _, file := range files {
		if *currentSize+file.Size > quota {
			return newFolder.ID, fmt.Errorf("quota exceeded")
		}

		sourceFile, err := os.Open(file.Path)
		if err != nil {
			continue
		}

		safeFilename := fmt.Sprintf("%d_copy_%s", time.Now().UnixNano(), file.Name)
		savePath := filepath.Join(userStoragePath, safeFilename)

		destFile, err := os.Create(savePath)
		if err != nil {
			sourceFile.Close()
			continue
		}

		if _, err := io.Copy(destFile, sourceFile); err == nil {
			newFile := models.File{
				Name:     file.Name,
				MimeType: file.MimeType,
				Size:     file.Size,
				Path:     savePath,
				FolderID: &newFolder.ID,
				UserID:   userID,
			}
			if DB.Create(&newFile).Error == nil {
				*currentSize += file.Size
			}
		}

		sourceFile.Close()
		destFile.Close()
	}

	var subfolders []models.Folder
	DB.Where("parent_id = ?", sourceFolderID).Find(&subfolders)
	for _, sf := range subfolders {
		_, err := copyFolderRecursive(userID, sf.ID, &newFolder.ID, sf.Name, currentSize, quota)
		if err != nil {
			return newFolder.ID, err
		}
	}

	return newFolder.ID, nil
}

func CopyFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderIDStr := c.Param("id")

	folderID, err := strconv.Atoi(folderIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var req CopyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var folder models.Folder
	if err := DB.Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	if req.TargetFolderID != nil {
		if *req.TargetFolderID == uint(folderID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot copy folder to itself"})
			return
		}
		// Also should technically check if target is a child of the folder being copied but it's okay for now.
		var targetFolder models.Folder
		if err := DB.Where("id = ?", *req.TargetFolderID).First(&targetFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if targetFolder.UserID != userID && !HasAccessToFolder(userID, *req.TargetFolderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "No access to target folder"})
			return
		}
	}

	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "User not found"})
		return
	}

	var totalSize int64
	DB.Model(&models.File{}).Where("user_id = ?", userID).Select("COALESCE(SUM(size), 0)").Scan(&totalSize)

	newFolderName := GetUniqueFolderName(userID, req.TargetFolderID, "Copy of "+folder.Name)

	newFolderID, err := copyFolderRecursive(userID, uint(folderID), req.TargetFolderID, newFolderName, &totalSize, currentUser.Quota)

	DB.Model(&currentUser).Update("used_space", totalSize)

	if err != nil && err.Error() == "quota exceeded" {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Kapasitas penyimpanan Anda penuh, sebagian file mungkin tidak tersalin."})
		return
	}

	var returnedFolder models.Folder
	DB.Where("id = ?", newFolderID).First(&returnedFolder)

	c.JSON(http.StatusOK, returnedFolder)
}

func RenameFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderID := c.Param("id")

	var req RenameReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var folder models.Folder
	if err := DB.Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	folder.Name = GetUniqueFolderName(userID, folder.ParentID, req.Name)
	if err := DB.Save(&folder).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to rename folder"})
		return
	}

	c.JSON(http.StatusOK, folder)
}

type MoveReq struct {
	TargetFolderID *uint `json:"target_folder_id"` // null means move to root
}

func MoveFile(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var req MoveReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var file models.File
	if err := DB.Where("id = ? AND user_id = ?", fileID, userID).First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	if req.TargetFolderID != nil {
		var targetFolder models.Folder
		if err := DB.Where("id = ?", *req.TargetFolderID).First(&targetFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if targetFolder.UserID != userID && !HasAccessToFolder(userID, *req.TargetFolderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "No access to target folder"})
			return
		}
	}

	file.FolderID = req.TargetFolderID
	if err := DB.Save(&file).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to move file"})
		return
	}

	c.JSON(http.StatusOK, file)
}

func MoveFolder(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderID := c.Param("id")

	var req MoveReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var folder models.Folder
	if err := DB.Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	if req.TargetFolderID != nil && *req.TargetFolderID == folder.ID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot move folder into itself"})
		return
	}

	if req.TargetFolderID != nil {
		var targetFolder models.Folder
		if err := DB.Where("id = ?", *req.TargetFolderID).First(&targetFolder).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Target folder not found"})
			return
		}
		if targetFolder.UserID != userID && !HasAccessToFolder(userID, *req.TargetFolderID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "No access to target folder"})
			return
		}
	}

	folder.ParentID = req.TargetFolderID
	if err := DB.Save(&folder).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to move folder"})
		return
	}

	c.JSON(http.StatusOK, folder)
}

func ListTrash(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var folders []models.Folder
	var files []models.File

	DB.Unscoped().Where("user_id = ? AND deleted_at IS NOT NULL", userID).Find(&folders)
	DB.Unscoped().Where("user_id = ? AND deleted_at IS NOT NULL", userID).Find(&files)

	c.JSON(http.StatusOK, gin.H{
		"folders": folders,
		"files":   files,
	})
}

func restoreFolderRecursive(userID string, folderID uint) {
	DB.Unscoped().Model(&models.File{}).Where("folder_id = ? AND user_id = ?", folderID, userID).Update("deleted_at", nil)

	var subfolders []models.Folder
	DB.Unscoped().Where("parent_id = ? AND user_id = ?", folderID, userID).Find(&subfolders)
	for _, sf := range subfolders {
		restoreFolderRecursive(userID, sf.ID)
	}
	DB.Unscoped().Model(&models.Folder{}).Where("id = ? AND user_id = ?", folderID, userID).Update("deleted_at", nil)
}

func RestoreItem(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	itemType := c.Param("type") // "file" or "folder"
	itemID := c.Param("id")

	if itemType == "file" {
		DB.Unscoped().Model(&models.File{}).Where("id = ? AND user_id = ?", itemID, userID).Update("deleted_at", nil)
	} else if itemType == "folder" {
		folderIDInt, _ := strconv.Atoi(itemID)
		restoreFolderRecursive(userID, uint(folderIDInt))
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid type"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Item restored"})
}

func EmptyTrash(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var files []models.File
	DB.Unscoped().Where("user_id = ? AND deleted_at IS NOT NULL", userID).Find(&files)

	for _, f := range files {
		os.Remove(f.Path)
	}

	DB.Unscoped().Where("user_id = ? AND deleted_at IS NOT NULL", userID).Delete(&models.File{})
	DB.Unscoped().Where("user_id = ? AND deleted_at IS NOT NULL", userID).Delete(&models.Folder{})

	c.JSON(http.StatusOK, gin.H{"message": "Trash emptied"})
}

func GetStorageQuota(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "User not found"})
		return
	}

	var totalSize int64
	DB.Model(&models.File{}).Where("user_id = ?", userID).Select("COALESCE(SUM(size), 0)").Scan(&totalSize)

	// Perbarui db cache if necessary (tapi gak harus, ini buat memastikan cache uptodate aja)
	DB.Model(&currentUser).Update("used_space", totalSize)

	c.JSON(http.StatusOK, gin.H{
		"used":  totalSize,
		"quota": currentUser.Quota,
	})
}

func ListDevices(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	var devices []models.Device
	DB.Where("user_id = ?", userID).Find(&devices)
	c.JSON(http.StatusOK, devices)
}

func RegisterDevice(c *gin.Context) {
	userID := c.MustGet("userID").(string)

	var req struct {
		Name      string `json:"name" binding:"required"`
		OS        string `json:"os"`
		IPAddress string `json:"ip_address"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var device models.Device
	// Upsert based on Name and UserID (or could use a Hardware ID if available)
	err := DB.Where("user_id = ? AND name = ?", userID, req.Name).First(&device).Error
	if err != nil {
		// New device
		device = models.Device{
			Name:      req.Name,
			OS:        req.OS,
			UserID:    userID,
			IPAddress: req.IPAddress,
			LastSync:  time.Now(),
		}
		if err := DB.Create(&device).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to register device"})
			return
		}
	} else {
		// Update existing device
		device.OS = req.OS
		device.IPAddress = req.IPAddress
		device.LastSync = time.Now()
		DB.Save(&device)
	}

	c.JSON(http.StatusOK, device)
}

func getFolderContentsRecursive(folderID uint, prefix string, promptBuilder *strings.Builder, depth int) {
	if depth > 5 { // Prevent deep recursion
		return
	}

	// Fetch files preloading user details
	var files []models.File
	DB.Preload("User").Where("folder_id = ?", folderID).Find(&files)
	for _, fl := range files {
		ownerDetails := fl.UserID
		if fl.User.FullName != "" {
			ownerDetails = fmt.Sprintf("%s (%s, Peran: %s)", fl.User.FullName, fl.UserID, fl.User.Role)
		}
		promptBuilder.WriteString(fmt.Sprintf("%s- %s (File, Pemilik/Pembuat: %s)\n", prefix, fl.Name, ownerDetails))
	}

	// Fetch subfolders preloading user details
	var subfolders []models.Folder
	DB.Preload("User").Where("parent_id = ?", folderID).Find(&subfolders)
	for _, sf := range subfolders {
		ownerDetails := sf.UserID
		if sf.User.FullName != "" {
			ownerDetails = fmt.Sprintf("%s (%s, Peran: %s)", sf.User.FullName, sf.UserID, sf.User.Role)
		}
		promptBuilder.WriteString(fmt.Sprintf("%s- %s/ (Folder, Pemilik/Pembuat: %s)\n", prefix, sf.Name, ownerDetails))
		getFolderContentsRecursive(sf.ID, prefix+"  ", promptBuilder, depth+1)
	}
}

func AnalyzeFolderAI(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderIDStr := c.Param("id")

	fid, err := strconv.ParseUint(folderIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid folder ID"})
		return
	}
	folderID := uint(fid)

	// Verify access & preload creator user details
	var folder models.Folder
	if err := DB.Preload("User").Where("id = ?", folderID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder tidak ditemukan"})
		return
	}

	if folder.UserID != userID && !HasAccessToFolder(userID, folderID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Akses ditolak"})
		return
	}

	// Fetch shares with OwnerUser preloaded to get official names
	var shares []models.Share
	DB.Preload("OwnerUser").Where("folder_id = ?", folderID).Find(&shares)

	// Formulate prompt
	var promptBuilder strings.Builder
	promptBuilder.WriteString("Sebagai asisten AI bernama BaknusAI, Anda wajib menganalisis data struktur folder berikut dan menampilkan hasilnya dalam format tabel Markdown yang rapi.\n\n")
	promptBuilder.WriteString("=== DATA FOLDER ===\n")
	promptBuilder.WriteString(fmt.Sprintf("Nama Folder Utama: %s\n", folder.Name))

	// Owner of the folder
	creatorName := folder.UserID
	if folder.User.FullName != "" {
		creatorName = fmt.Sprintf("%s (%s, Peran: %s)", folder.User.FullName, folder.UserID, folder.User.Role)
	}
	promptBuilder.WriteString(fmt.Sprintf("Pemilik Resmi / Pembuat Folder: %s\n", creatorName))

	promptBuilder.WriteString("\n=== DAFTAR HIERARKI SUBFOLDER & FILE ===\n")
	var hierarchyBuilder strings.Builder
	getFolderContentsRecursive(folderID, "", &hierarchyBuilder, 1)

	if hierarchyBuilder.Len() == 0 {
		promptBuilder.WriteString("- Folder ini kosong (tidak ada subfolder atau file)\n")
	} else {
		promptBuilder.WriteString(hierarchyBuilder.String())
	}

	promptBuilder.WriteString("\n=== DAFTAR BERBAGI/SHARING ===\n")
	if len(shares) == 0 {
		promptBuilder.WriteString("- Tidak dibagikan dengan siapa-siapa (hanya pemilik)\n")
	} else {
		for _, sh := range shares {
			roleOrEmail := sh.SharedWith
			if strings.HasPrefix(roleOrEmail, "ROLE:") {
				roleOrEmail = "Grup " + strings.TrimPrefix(roleOrEmail, "ROLE:")
			} else if strings.HasPrefix(roleOrEmail, "CLASS:") {
				roleOrEmail = "Kelas " + strings.TrimPrefix(roleOrEmail, "CLASS:")
			}

			sharerName := sh.SharedBy
			if sh.OwnerUser != nil && sh.OwnerUser.FullName != "" {
				sharerName = fmt.Sprintf("%s (%s, Peran: %s)", sh.OwnerUser.FullName, sh.SharedBy, sh.OwnerUser.Role)
			}
			promptBuilder.WriteString(fmt.Sprintf("- Dibagikan dengan: %s (Oleh: %s)\n", roleOrEmail, sharerName))
		}
	}

	promptBuilder.WriteString("\n=== INSTRUKSI STRUKTUR JAWABAN ===\n")
	promptBuilder.WriteString("Tampilkan respon Anda dengan susunan wajib berikut:\n")
	promptBuilder.WriteString("1. **Pembuat/Pemilik Resmi Folder**: Tuliskan nama lengkap resmi pembuat folder beserta email dan perannya secara jelas di bagian paling atas dengan format tebal.\n")
	promptBuilder.WriteString("2. **Tabel Struktur & Kepemilikan**: Buat sebuah tabel Markdown dengan kolom: `Tipe` (Folder/File), `Nama Item`, `Pemilik/Pembuat`, `Status Berbagi` (Dibagikan dengan siapa saja). Masukkan semua file (seperti file docx, pdf, xlsx, dll.) dan subfolder ke dalam tabel ini beserta pemilik resminya.\n")
	promptBuilder.WriteString("3. **Ringkasan Analisis**: Tulis 2-3 kalimat penjelasan ringkas tentang isi folder ini.\n")
	promptBuilder.WriteString("PENTING: Gunakan Bahasa Indonesia yang ramah, sopan, dan profesional. Pastikan format tabel Markdown Anda valid dan rapi agar mudah dibaca.\n")

	// Call local Ollama AI
	// URL: http://192.168.100.129:11434/api/generate
	// Method: POST
	// Body: {"model": "gemma2:9b", "prompt": "<prompt>", "stream": false}
	type OllamaRequest struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		Stream bool   `json:"stream"`
	}

	ollamaReq := OllamaRequest{
		Model:  "gemma2:9b",
		Prompt: promptBuilder.String(),
		Stream: false,
	}

	jsonBytes, err := json.Marshal(ollamaReq)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Gagal memproses request AI"})
		return
	}

	// Create client with timeout to prevent hanging
	client := &http.Client{
		Timeout: 5 * time.Minute,
	}

	resp, err := client.Post("http://192.168.100.129:11434/api/generate", "application/json", bytes.NewBuffer(jsonBytes))
	if err != nil {
		log.Printf("Error calling local Ollama: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("Tidak dapat terhubung ke server BaknusAI (%v). Pastikan server Ollama aktif.", err)})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("Server BaknusAI mengembalikan status error: %d", resp.StatusCode)})
		return
	}

	type OllamaResponse struct {
		Response string `json:"response"`
	}

	var ollamaResp OllamaResponse
	if err := json.NewDecoder(resp.Body).Decode(&ollamaResp); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Gagal membaca respon dari BaknusAI"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"analysis": ollamaResp.Response,
	})
}

func SaveAIAnalysis(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	folderIDStr := c.Param("id")

	fid, err := strconv.ParseUint(folderIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid folder ID"})
		return
	}
	folderID := uint(fid)

	// Verify access
	var folder models.Folder
	if err := DB.Where("id = ?", folderID).First(&folder).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder tidak ditemukan"})
		return
	}

	if folder.UserID != userID && !HasAccessToFolder(userID, folderID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Akses ditolak"})
		return
	}

	type SaveReq struct {
		Analysis string `json:"analysis" binding:"required"`
	}
	var req SaveReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	userStoragePath := filepath.Join("storage", userID)
	os.MkdirAll(userStoragePath, os.ModePerm)

	// Clean folder name to use in filename
	cleanFolderName := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == ' ' {
			return r
		}
		return -1
	}, folder.Name)
	cleanFolderName = strings.TrimSpace(cleanFolderName)
	if cleanFolderName == "" {
		cleanFolderName = "Folder"
	}

	fileName := fmt.Sprintf("Analisis_BaknusAI_%s.doc", cleanFolderName)
	safeFilename := fmt.Sprintf("%d_%s", time.Now().UnixNano(), fileName)
	savePath := filepath.Join(userStoragePath, safeFilename)

	htmlContent := markdownToHTML(req.Analysis)

	if err := os.WriteFile(savePath, []byte(htmlContent), 0644); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Gagal menyimpan file ke storage"})
		return
	}

	fileRecord := models.File{
		Name:     fileName,
		MimeType: "application/msword",
		Size:     int64(len(htmlContent)),
		Path:     savePath,
		FolderID: nil, // null means root
		UserID:   userID,
	}

	if err := DB.Create(&fileRecord).Error; err != nil {
		os.Remove(savePath)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Gagal menyimpan metadata file ke database"})
		return
	}

	c.JSON(http.StatusOK, fileRecord)
}

func markdownToHTML(md string) string {
	lines := strings.Split(md, "\n")
	var html strings.Builder

	html.WriteString("<!DOCTYPE html>\n<html>\n<head>\n<meta charset=\"utf-8\">\n<style>\n")
	html.WriteString("body { font-family: Arial, sans-serif; line-height: 1.6; margin: 40px; color: #333; }\n")
	html.WriteString("h1, h2, h3, h4 { color: #1a5c96; }\n")
	html.WriteString("table { border-collapse: collapse; width: 100%; margin-top: 20px; margin-bottom: 20px; }\n")
	html.WriteString("th, td { border: 1px solid #ddd; padding: 12px; text-align: left; }\n")
	html.WriteString("th { background-color: #f8f9fa; font-weight: bold; color: #333; }\n")
	html.WriteString("tr:nth-child(even) { background-color: #f9f9f9; }\n")
	html.WriteString("ul { padding-left: 20px; }\n")
	html.WriteString("li { margin-bottom: 8px; }\n")
	html.WriteString("</style>\n</head>\n<body>\n")

	inList := false
	inTable := false
	var tableRows []string

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])

		// Table handling
		if strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|") {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			tableRows = append(tableRows, line)
			inTable = true
			continue
		} else {
			if inTable {
				// We finished a table block, process it
				html.WriteString("<table>\n")
				hasHeader := false
				for _, row := range tableRows {
					// Check if it's separator row (e.g. | --- | --- |)
					cleanRow := strings.ReplaceAll(row, " ", "")
					if strings.Contains(cleanRow, "|---|") || strings.Contains(cleanRow, "|:-") || strings.Contains(cleanRow, "|-:") {
						continue // skip separator line
					}

					// Split cells
					cells := strings.Split(row, "|")
					if len(cells) > 2 {
						cells = cells[1 : len(cells)-1]
					}

					html.WriteString("  <tr>\n")
					for _, cell := range cells {
						val := strings.TrimSpace(cell)
						val = parseInlineMarkdown(val)
						if !hasHeader {
							html.WriteString(fmt.Sprintf("    <th>%s</th>\n", val))
						} else {
							html.WriteString(fmt.Sprintf("    <td>%s</td>\n", val))
						}
					}
					html.WriteString("  </tr>\n")
					hasHeader = true
				}
				html.WriteString("</table>\n")
				tableRows = nil
				inTable = false
			}
		}

		if line == "" {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			html.WriteString("<p>&nbsp;</p>\n")
			continue
		}

		// Headers
		if strings.HasPrefix(line, "### ") {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			html.WriteString(fmt.Sprintf("<h3>%s</h3>\n", parseInlineMarkdown(strings.TrimPrefix(line, "### "))))
		} else if strings.HasPrefix(line, "## ") {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			html.WriteString(fmt.Sprintf("<h2>%s</h2>\n", parseInlineMarkdown(strings.TrimPrefix(line, "## "))))
		} else if strings.HasPrefix(line, "# ") {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			html.WriteString(fmt.Sprintf("<h1>%s</h1>\n", parseInlineMarkdown(strings.TrimPrefix(line, "# "))))
		} else if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			if !inList {
				html.WriteString("<ul>\n")
				inList = true
			}
			val := strings.TrimPrefix(line, "- ")
			val = strings.TrimPrefix(val, "* ")
			html.WriteString(fmt.Sprintf("  <li>%s</li>\n", parseInlineMarkdown(val)))
		} else {
			if inList {
				html.WriteString("</ul>\n")
				inList = false
			}
			html.WriteString(fmt.Sprintf("<p>%s</p>\n", parseInlineMarkdown(line)))
		}
	}

	// Cleanup dangling blocks
	if inTable && len(tableRows) > 0 {
		html.WriteString("<table>\n")
		hasHeader := false
		for _, row := range tableRows {
			cleanRow := strings.ReplaceAll(row, " ", "")
			if strings.Contains(cleanRow, "|---|") || strings.Contains(cleanRow, "|:-") || strings.Contains(cleanRow, "|-:") {
				continue
			}
			cells := strings.Split(row, "|")
			if len(cells) > 2 {
				cells = cells[1 : len(cells)-1]
			}
			html.WriteString("  <tr>\n")
			for _, cell := range cells {
				val := strings.TrimSpace(cell)
				val = parseInlineMarkdown(val)
				if !hasHeader {
					html.WriteString(fmt.Sprintf("    <th>%s</th>\n", val))
				} else {
					html.WriteString(fmt.Sprintf("    <td>%s</td>\n", val))
				}
			}
			html.WriteString("  </tr>\n")
			hasHeader = true
		}
		html.WriteString("</table>\n")
	}
	if inList {
		html.WriteString("</ul>\n")
	}

	html.WriteString("</body>\n</html>")
	return html.String()
}

func parseInlineMarkdown(text string) string {
	reBold := regexp.MustCompile(`\*\*(.*?)\*\*`)
	text = reBold.ReplaceAllString(text, "<strong>$1</strong>")

	reItalic := regexp.MustCompile(`\*(.*?)\*`)
	text = reItalic.ReplaceAllString(text, "<em>$1</em>")

	return text
}

// GetFolderContributors returns distinct full names of users who contributed files/folders to the directory recursively
func GetFolderContributors(folderID uint) []string {
	var subfolderIDs []uint
	query := `
		WITH RECURSIVE subfolders AS (
			SELECT id FROM folders WHERE id = ? AND deleted_at IS NULL
			UNION ALL
			SELECT f.id FROM folders f
			INNER JOIN subfolders sf ON f.parent_id = sf.id
			WHERE f.deleted_at IS NULL
		)
		SELECT id FROM subfolders;
	`
	if err := DB.Raw(query, folderID).Scan(&subfolderIDs).Error; err != nil {
		return []string{}
	}

	if len(subfolderIDs) == 0 {
		return []string{}
	}

	var userIDs []string
	contributorQuery := `
		SELECT DISTINCT user_id FROM (
			SELECT user_id FROM files WHERE folder_id IN (?) AND deleted_at IS NULL
			UNION
			SELECT user_id FROM folders WHERE parent_id IN (?) AND deleted_at IS NULL
		) AS contribs
	`
	if err := DB.Raw(contributorQuery, subfolderIDs, subfolderIDs).Scan(&userIDs).Error; err != nil {
		return []string{}
	}

	if len(userIDs) == 0 {
		return []string{}
	}

	var names []string
	var users []models.User
	if err := DB.Where("id IN (?)", userIDs).Find(&users).Error; err == nil {
		for _, u := range users {
			name := u.FullName
			if name == "" {
				name = u.Email
			}
			names = append(names, name)
		}
	}

	if names == nil {
		return []string{}
	}

	return names
}

func GetFileMetadata(c *gin.Context) {
	userID := c.MustGet("userID").(string)
	fileID := c.Param("id")

	var file models.File
	var currentUser models.User
	if err := DB.Where("id = ?", userID).First(&currentUser).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not found"})
		return
	}
	isAdmin := strings.ToLower(currentUser.Role) == "admin"

	if err := DB.Preload("User").Where("id = ?", fileID).First(&file).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	if isAdmin || file.UserID == userID {
		goto proceed
	}

	{
		var share models.Share
		if errShare := DB.Where("file_id = ? AND (shared_with = ? OR shared_with = ? OR shared_with = ?)", file.ID, currentUser.Email, "ROLE:"+currentUser.Role, "CLASS:"+currentUser.Class).First(&share).Error; errShare == nil {
			goto proceed
		}

		if file.FolderID != nil {
			hasAccess, isBlindDrop := CheckFolderAccess(userID, *file.FolderID)
			if hasAccess {
				if isBlindDrop {
					var parentShare models.Share
					currentFolderID := file.FolderID
					for currentFolderID != nil {
						if errShare := DB.Where("folder_id = ? AND (shared_with = ? OR shared_with = ? OR shared_with = ?)", *currentFolderID, currentUser.Email, "ROLE:"+currentUser.Role, "CLASS:"+currentUser.Class).First(&parentShare).Error; errShare == nil {
							break
						}
						var fld models.Folder
						if errFld := DB.Where("id = ?", *currentFolderID).First(&fld).Error; errFld != nil || fld.ParentID == nil {
							break
						}
						currentFolderID = fld.ParentID
					}
					if file.UserID == userID || parentShare.SharedBy == userID {
						goto proceed
					}
				} else {
					goto proceed
				}
			}
		}
	}

	c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
	return

proceed:
	file.OwnerName = file.User.FullName
	if file.OwnerName == "" {
		file.OwnerName = file.User.Email
	}
	file.OwnerRole = file.User.Role
	file.CanEdit, file.CanDownload = GetItemPermissions(currentUser, file.UserID, file.FolderID, &file.ID)

	c.JSON(http.StatusOK, file)
}

