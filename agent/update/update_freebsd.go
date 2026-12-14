package update

import (
	"fmt"

	"flashcat.cloud/categraf/pkg/netx"
)

func Update(tar string, _ netx.FamilyPolicy) error {
	return fmt.Errorf("linux support only")
}
