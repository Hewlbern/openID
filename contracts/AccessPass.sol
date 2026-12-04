// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.24;

/// AccessPass is the Base NFT that grants read access to one OpenID resource.
/// tokenURI is the resource URL. The current holder is the reader.
contract AccessPass {
    string public constant name = "OpenID Access Pass";
    string public constant symbol = "OIDPASS";

    address public minter;
    uint256 public nextId = 1;

    mapping(uint256 => address) private owners;
    mapping(address => uint256) private balances;
    mapping(uint256 => string) private uris;
    mapping(uint256 => address) public getApproved;

    event Transfer(address indexed from, address indexed to, uint256 indexed tokenId);
    event Approval(address indexed owner, address indexed approved, uint256 indexed tokenId);

    error NotMinter();
    error BadRecipient();
    error NotHolder();

    constructor() {
        minter = msg.sender;
    }

    function ownerOf(uint256 id) external view returns (address) {
        address o = owners[id];
        require(o != address(0), "missing");
        return o;
    }

    function balanceOf(address account) external view returns (uint256) {
        require(account != address(0), "zero");
        return balances[account];
    }

    function tokenURI(uint256 id) external view returns (string memory) {
        require(owners[id] != address(0), "missing");
        return uris[id];
    }

    function mint(address to, string calldata uri) external returns (uint256 id) {
        if (msg.sender != minter) revert NotMinter();
        if (to == address(0)) revert BadRecipient();
        id = nextId++;
        owners[id] = to;
        balances[to] += 1;
        uris[id] = uri;
        emit Transfer(address(0), to, id);
    }

    function approve(address to, uint256 id) external {
        address o = owners[id];
        if (msg.sender != o) revert NotHolder();
        getApproved[id] = to;
        emit Approval(o, to, id);
    }

    function transferFrom(address from, address to, uint256 id) external {
        address o = owners[id];
        if (o != from || to == address(0)) revert BadRecipient();
        if (msg.sender != o && msg.sender != getApproved[id]) revert NotHolder();
        balances[from] -= 1;
        balances[to] += 1;
        owners[id] = to;
        delete getApproved[id];
        emit Transfer(from, to, id);
    }
}
