// This file is licensed under the MIT License.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright © 2015 Kentaro Kuribayashi <kentarok@gmail.com>
// Copyright 2014-present Datadog, Inc.

package filesystem

type FileSystem struct{}

const name = "filesystem"

func (fs *FileSystem) Name() string {
	return name
}

func (fs *FileSystem) Collect() (result any, err error) {
	result, err = getFileSystemInfo()
	return
}
