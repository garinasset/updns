include $(TOPDIR)/rules.mk

PKG_NAME:=luci-app-updns
PKG_VERSION:=1.0.43
PKG_RELEASE:=1
PKG_LICENSE:=LicenseRef-updns-License
PKG_PO_VERSION:=$(PKG_VERSION)-r$(PKG_RELEASE)

LUCI_TITLE:=LuCI support for updns
LUCI_DEPENDS:=+luci-base +updns
LUCI_PKGARCH:=all

include ../../luci.mk

# call BuildPackage - OpenWrt buildroot signature
