// keygen 生成 OPAQUE 服务端密钥材料
//
// 输出单值 base64（ServerKeyMaterial.Encode），写入仓库根 .env：
//
//	GANRAG_OPAQUE_KEY_MATERIAL=<输出值>
//
// 该值含服务端私钥、公钥、OPRF 全局种子与身份，必须长期稳定：
// 轮换会导致所有已注册用户的 Envelope 失效（只能重新注册）。
package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"os"

	"github.com/bytemare/opaque"

	svcconfig "github.com/gangantongxue/GanRAG/service/user/internal/config"
)

func main() {
	identity := flag.String("identity", svcconfig.DefaultOpaqueServerIdentity, "服务端身份（须与 opaque.server_identity 配置一致）")
	flag.Parse()

	conf := opaque.DefaultConfiguration()
	secret, public := conf.KeyGen()
	skm := &opaque.ServerKeyMaterial{
		PrivateKey:     secret,
		PublicKeyBytes: public.Encode(),
		OPRFGlobalSeed: conf.GenerateOPRFSeed(),
		Identity:       []byte(*identity),
	}

	fmt.Fprintf(os.Stderr, "identity=%s suite=%s\n", *identity, svcconfig.DefaultOpaqueSuite)
	fmt.Println(base64.StdEncoding.EncodeToString(skm.Encode()))
}
