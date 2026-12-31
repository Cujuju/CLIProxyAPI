package usage

import "github.com/gin-gonic/gin"

// A gin upgrade that changes this signature would otherwise only fail a runtime type assertion.
var _ ginValueGetter = (*gin.Context)(nil)
