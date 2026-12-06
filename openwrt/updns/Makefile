include $(TOPDIR)/rules.mk

PKG_NAME:=updns
PKG_VERSION:=1.26.12
PKG_RELEASE:=10

PKG_SOURCE:=$(PKG_NAME)-$(PKG_VERSION).tar.gz
PKG_SOURCE_URL:=file://$(TOPDIR)/dl
PKG_HASH:=skip
PKG_BUILD_DIR:=$(BUILD_DIR)/$(PKG_NAME)-$(PKG_VERSION)

PKG_MAINTAINER:=updns Community
PKG_LICENSE:=MPL-2.0
PKG_LICENSE_FILES:=LICENSE
PKG_BUILD_DEPENDS:=golang/host
PKG_BUILD_PARALLEL:=1

GO_PKG:=github.com/garinasset/updns
GO_PKG_BUILD_PKG:=github.com/garinasset/updns/cmd/updns
GO_PKG_LDFLAGS_X:=main.Version=$(PKG_VERSION)-r$(PKG_RELEASE)

include $(INCLUDE_DIR)/package.mk
include $(TOPDIR)/feeds/packages/lang/golang/golang-package.mk

ifneq ($(filter $(ARCH_PACKAGES),mips_24kc mipsel_24kc mipsel_24kc_24kf mipsel_74kc),)
  GO_CFLAGS_TO_REMOVE+=-mips16 -minterlink-mips16
endif

define Package/updns
  SECTION:=net
  CATEGORY:=Network
  SUBMENU:=DNS
  TITLE:=updns upstream DNS server
  URL:=https://github.com/garinasset/updns
  DEPENDS:=$(GO_ARCH_DEPENDS) +ca-bundle +nftables +rpcd +ubus +uci
endef

# 描述 - 软件包
define Package/updns/description
  Turnout DNS (application name: updns) is a local DNS server for OpenWrt. Compared with dnsmasq,
  it provides more flexible DNS routing and seamless integration with NFT sets. In addition, 
  it supports DoT`and`DoH, along with features such as proactive prefetching, ad blocking, 
  and DNS auditing.
endef

define Package/updns/conffiles
/etc/config/updns
endef

define Package/updns/postinst
#!/bin/sh
if [ -n "$${IPKG_INSTROOT}" ]; then
	/bin/sh "$${IPKG_INSTROOT}/etc/rc.common" "$${IPKG_INSTROOT}/etc/init.d/updns" disable || exit 1
else
	/etc/init.d/ucitrack restart || exit 1
	/usr/bin/updns -c /etc/config/updns -action integration-upgrade || exit 1
fi
exit 0
endef

define Build/Prepare
	$(call Build/Prepare/Default)
	$(call GoPackage/Build/Prepare)
endef

define Build/Compile
	$(call GoPackage/Build/Compile)
endef

define Package/updns/install
	$(INSTALL_DIR) $(1)/usr/bin
	$(INSTALL_BIN) $(GO_PKG_BUILD_BIN_DIR)/updns $(1)/usr/bin/updns
	$(INSTALL_DIR) $(1)/etc/init.d
	$(INSTALL_BIN) ./root/etc/init.d/updns $(1)/etc/init.d/updns
	$(INSTALL_DIR) $(1)/usr/libexec
	$(INSTALL_BIN) ./root/usr/libexec/updns-uci-reload $(1)/usr/libexec/updns-uci-reload
	$(INSTALL_BIN) ./root/usr/libexec/updns-domainlists $(1)/usr/libexec/updns-domainlists
	$(INSTALL_DIR) $(1)/usr/share/ucitrack
	$(INSTALL_DATA) ./root/usr/share/ucitrack/updns.json $(1)/usr/share/ucitrack/updns.json
	$(INSTALL_DIR) $(1)/usr/share/licenses/updns
	$(INSTALL_DATA) $(PKG_BUILD_DIR)/LICENSE $(1)/usr/share/licenses/updns/LICENSE
	$(INSTALL_DATA) $(PKG_BUILD_DIR)/NOTICE $(1)/usr/share/licenses/updns/NOTICE
	$(INSTALL_DATA) $(PKG_BUILD_DIR)/THIRD_PARTY_NOTICES.md $(1)/usr/share/licenses/updns/THIRD_PARTY_NOTICES.md
	$(INSTALL_DIR) $(1)/etc/config
	$(INSTALL_CONF) ./root/etc/config/updns $(1)/etc/config/updns
	$(INSTALL_DIR) $(1)/etc/updns/domainlists
	$(INSTALL_DIR) $(1)/lib/upgrade/keep.d
	$(INSTALL_DATA) ./root/lib/upgrade/keep.d/updns $(1)/lib/upgrade/keep.d/updns
endef

$(eval $(call GoBinPackage,updns))
$(eval $(call BuildPackage,updns))
