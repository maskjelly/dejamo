package view_test

const atimeOnlyGap = "darwin: TestKnownGapAtimeOnlyRestoreOnAPFS"

func platformRows() []tableRow { return nil }

// O_NOATIME does not exist on macOS.
const noatimeGap = ""
