package sparse

import "os"

func openBufferedFile(name string, flag int, perm os.FileMode, create bool) (*os.File, error) {
	file, err := openShareDelete(name, flag, perm)
	if err != nil && create {
		flag = os.O_RDWR | os.O_CREATE | os.O_TRUNC
		file, err = openShareDelete(name, flag, 0666)
	}
	if err != nil {
		return nil, err
	}
	return markSparse(file, flag)
}
